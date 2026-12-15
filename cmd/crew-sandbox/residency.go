package main

// One task at a time in the guest, and a guest that belongs to one repository.
//
// The guest is a single persistent VM with a single home directory, and repository
// mode hands a fresh GitHub token to it on every run. Two exposures follow from that,
// and neither is closed by serializing runs alone.
//
// A background process one task leaves behind outlives its command: the process group
// is ended only when a run is cancelled, so a normal exit leaves it running. It can
// then wait for the next task's token file to appear and read it. And state one task
// writes inside the guest - a git hook or a credential helper in a leftover clone, the
// home directory's git config or login profile - is executed by the next task's own
// fetch and push, with that task's fresh token already on disk.
//
// This file adds the two stopgaps that need no new machinery. A lock, so two tasks
// cannot be resident at once, and a guest that is destroyed and re-created whenever
// the repository changes, so no leftover state meets a fresh credential. What a
// repository change cannot cover is a second task in the *same* repository: that guest
// survives by design, because surviving is what makes a repeat run cheap, so state left
// there can still meet the next task's token. Per-task users and the bundle-based
// transfer are the changes that close it; they are separate work, and SECURITY.md says
// what this does not cover.

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// residencyLock is the host-side mutual-exclusion lock for one guest name. The
// zero value is not usable; acquireResidency returns one, and a nil lock releases
// nothing, so a caller that returns before taking it needs no special case.
type residencyLock struct {
	path string
	file *os.File
}

// guestStatePath is where the host keeps state about one guest: the per-user
// configuration directory, beside the broker's socket, which is the account-private
// place for state about this account's one guest. Nothing in the guest can reach the
// directory, so a task can neither read nor forge any of it.
//
// The name is hex-encoded rather than used as it was typed, so no --name can name a
// directory above that one.
func guestStatePath(name, suffix string) (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("no per-user config directory for the guest's state: %w", err)
	}
	return filepath.Join(dir, "crew-sandbox", "guest-"+hex.EncodeToString([]byte(name))+suffix), nil
}

// residencyPath is where the lock for a guest lives.
func residencyPath(name string) (string, error) {
	return guestStatePath(name, ".lock")
}

// acquireResidency takes the lock for a guest without waiting.
//
// Not waiting is the decision: the honest case is an orchestrator that started a second
// task by mistake, and it should be told at once rather than left queued behind a run
// that may take as long as the agent's work does. The refusal names the holder.
//
// The lock is flock(2) on an open descriptor, not the existence of a file. That is the
// whole of the crash story: the kernel drops the lock when the process holding it exits,
// for any reason, including SIGKILL or a crash, so a crashed run cannot leave a stale
// lock behind, and nothing has to time out, be cleaned up by hand, or guess whether a
// holder is alive. A lock file left on disk records who last held it and gates nothing;
// only a live descriptor in another process can. An O_EXCL pid file was the alternative
// and is worse than no lock at all here: a crashed run would leave a file that blocks
// every later run until an operator found and removed it.
func acquireResidency(name string) (*residencyLock, error) {
	path, err := residencyPath(name)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("the guest lock directory: %w", err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("the guest lock %s: %w", path, err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		holder := residentHolder(file)
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, fmt.Errorf(
				"%s is resident in another task (%s); a guest holds one task at a time, because it is one home directory and one credential. Wait for that run to exit - the kernel releases the lock when its process exits, including a crash - then run this task again",
				name, holder,
			)
		}
		return nil, fmt.Errorf("the guest lock %s: %w", path, err)
	}
	// The holder record is for the refusal message only, so a failure to write it must
	// not cost the operator a run they hold the lock for.
	holder := fmt.Sprintf("pid %d, since %s", os.Getpid(), time.Now().UTC().Format(time.RFC3339))
	if err := file.Truncate(0); err == nil {
		if _, err := file.WriteAt([]byte(holder+"\n"), 0); err == nil {
			_ = file.Sync()
		}
	}
	return &residencyLock{path: path, file: file}, nil
}

// residentHolder reads back what the current holder recorded, for the refusal message.
// An unreadable or empty record is not a reason to change the answer: the lock is held
// either way, and the message simply cannot say by whom.
func residentHolder(file *os.File) string {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "the holder did not record itself"
	}
	body, err := io.ReadAll(io.LimitReader(file, 200))
	if err != nil || len(strings.TrimSpace(string(body))) == 0 {
		return "the holder did not record itself"
	}
	return strings.TrimSpace(string(body))
}

// lockGuest takes the guest's residency lock for a command that puts a task in the
// guest or discards what is in it, with the command's own name in the refusal.
func lockGuest(command, name string) (*residencyLock, error) {
	lock, err := acquireResidency(name)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", command, err)
	}
	return lock, nil
}

// releaseGuest releases a lock a command took, reporting a failure on stderr. The
// command has already produced its own result by then, so the exit status belongs to
// the command rather than to its cleanup, but a lock that was not released cleanly is
// worth seeing.
func releaseGuest(lock *residencyLock) {
	if err := lock.Release(); err != nil {
		fmt.Fprintf(os.Stderr, "crew-sandbox: the guest lock at %s was not released cleanly: %v\n", lock.path, err)
	}
}

// Release drops the lock. It is safe to call on a lock that was never taken and more
// than once, so every caller can defer it without a nil check or a flag.
func (l *residencyLock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	// Closing the descriptor is what releases an flock, so the explicit unlock is for
	// the reader and for the error it can report; a close error is otherwise silent.
	unlockErr := syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	closeErr := l.file.Close()
	l.file = nil
	return errors.Join(unlockErr, closeErr)
}
