package broker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// Revoked is the broker's answer to POST /revoke-all.
type Revoked struct {
	Tasks   int `json:"tasks"`
	Revoked int `json:"revoked"`
}

// unixTransport dials socketPath for every request. The host in the URL is a
// placeholder: a Unix socket has no host, and this transport never resolves one. It
// is the client half of the broker's authentication - the kernel decides who may
// connect to the socket, so there is no credential to send.
func unixTransport(socketPath string) *http.Transport {
	return &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "unix", socketPath)
		},
	}
}

// RevokeAll asks a running broker to revoke every token it remembers. Tokens are
// memory-only, so a broker that is not running has none to revoke; the caller
// treats that case separately from a broker that answers with an error.
func RevokeAll(ctx context.Context, socketPath string) (Revoked, error) {
	request, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		"http://broker/revoke-all",
		nil,
	)
	if err != nil {
		return Revoked{}, err
	}
	client := &http.Client{Timeout: 60 * time.Second, Transport: unixTransport(socketPath)}
	response, err := client.Do(request)
	if err != nil {
		return Revoked{}, err
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 512))
		return Revoked{}, fmt.Errorf(
			"broker /revoke-all: %s: %s",
			response.Status,
			strings.TrimSpace(string(body)),
		)
	}
	var revoked Revoked
	if err := json.NewDecoder(response.Body).Decode(&revoked); err != nil {
		return Revoked{}, fmt.Errorf("broker /revoke-all: %w", err)
	}
	return revoked, nil
}
