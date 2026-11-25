# The darwin module is only a configuration once nix-darwin has evaluated it: a
# misspelled option, a bad `ProgramArguments` type or a missing `system.primaryUser`
# stays invisible until someone runs `darwin-rebuild`. This evaluates a host
# configuration with the services enabled and asserts what launchd would be given.
#
# It produces a text file, so `nix flake check` verifies the host configuration at
# evaluation time on the host it is built for, without activating anything.
{
  lib,
  pkgs,
  nixpkgs,
  nix-darwin,
  crew-sandbox,
}:
let
  # The module is Darwin-only, but it must evaluate from either system so a Linux
  # CI job still type-checks it rather than silently skipping the check.
  darwinPkgs = nixpkgs.legacyPackages.aarch64-darwin;

  # `hostExtra` is an extra module for the consumer's own nix-darwin settings,
  # which is how the assertions below prove the module states a default instead of
  # overwriting the machine's owner.
  mkHostWith =
    hostExtra: extra:
    nix-darwin.lib.darwinSystem {
      system = "aarch64-darwin";
      modules = [
        ../modules/darwin.nix
        hostExtra
        {
          # nix-darwin requires this for `launchd.user.agents`, and the agents run
          # as this user. A consuming configuration sets it to the operator.
          system.primaryUser = "operator";
          system.stateVersion = 6;
          nixpkgs.hostPlatform = "aarch64-darwin";
          services.crew-sandbox = {
            enable = true;
            package = crew-sandbox;
          }
          // extra;
        }
      ];
    };

  mkHost = mkHostWith { };

  # A host whose owner already sets a power value. The module must not collide
  # with that definition, and must not silently win: its `mkDefault` loses.
  consumerPower = mkHostWith { power.sleep.computer = 15; } { };

  # Every setting named, so the assertion covers the flags rather than the
  # defaults alone.
  full = mkHost {
    instanceName = "crew-sandbox";
    proxy = {
      port = 3128;
      modelPort = 3130;
      upstream = "https://api.example.test";
      keySecret = "CREW_MODEL_KEY";
    };
    broker = {
      appID = "123";
      port = 3129;
    };
    proxy.extraArgs = [
      "--model-token-file"
      "/etc/crew-sandbox/model-token"
    ];
  };

  disabled = mkHost {
    enable = false;
  };

  # The opt-in half: auto-login on, and the two power settings turned off.
  autoLogin = mkHost {
    headless.autoLogin = true;
  };

  noHeadless = mkHost {
    headless = {
      stayAwake = false;
      restartAfterPowerFailure = false;
    };
  };

  # The one way the module could go quiet: auto-login on with no account to start.
  # `mkForce` because the base module in `mkHostWith` names the primary user.
  noPrimaryUser = mkHostWith { system.primaryUser = lib.mkForce null; } {
    headless.autoLogin = true;
  };

  inherit (full) config;

  # nix-darwin applies the power settings through its own activation script, so
  # the assertion is on the command that would run, not only on the option value.
  powerScript = config.system.activationScripts.power.text;
  # `system.defaults.loginwindow.*` lands in the `defaults` activation script, so
  # the auto-login write is asserted where nix-darwin would actually run it.
  loginScript = autoLogin.config.system.activationScripts.defaults.text;

  # The plist is generated from `serviceConfig`, which is what launchd reads.
  proxy = config.launchd.user.agents.crew-sandbox-proxy.serviceConfig;
  broker = config.launchd.user.agents.crew-sandbox-broker.serviceConfig;

  joined = args: lib.concatStringsSep " " (map toString args);

  cfgLogDir = config.services.crew-sandbox.logDirectory;

  # The vault question the module exists to answer: these are user agents in a GUI
  # session, not root daemons that start before login.
  isUserAgent = lib.hasAttr "crew-sandbox-proxy" config.launchd.user.agents;
  # nix-darwin brings its own daemons (`nix-daemon`, `activate-system`), so the
  # assertion is that this module added none, not that the attrset is empty.
  noCrewDaemon =
    !(lib.any (n: lib.hasPrefix "crew-sandbox" n) (lib.attrNames config.launchd.daemons));

  # The flags the wrapper will run with, settled by the module.
  proxyArgs = config.services.crew-sandbox._proxyArgs;
  brokerArgs = config.services.crew-sandbox._brokerArgs;

  expected = {
    # A user agent, and no system daemon: a daemon would start before login, where
    # the vault has nobody to approve its prompt.
    "a user agent is registered" = isUserAgent;
    "no crew-sandbox launch daemon is registered" = noCrewDaemon;

    # RunAtLoad is what starts the service in the session; without it the agent
    # exists but never runs until something asks for it.
    "the proxy runs at login" = proxy.RunAtLoad;
    "the broker runs at login" = broker.RunAtLoad;

    # Restart on failure only: a clean exit is a deliberate stop.
    "the proxy restarts only on failure" = proxy.KeepAlive.SuccessfulExit == false;
    "the broker restarts only on failure" = broker.KeepAlive.SuccessfulExit == false;

    # The proxy is given the provider and the secret name as flags, not baked
    # into the binary: that is the provider seam.
    "the proxy names its upstream" = lib.hasInfix "--model-upstream https://api.example.test" (
      joined proxyArgs
    );
    "the proxy names the key secret" = lib.hasInfix "--model-key-env CREW_MODEL_KEY" (joined proxyArgs);
    "the proxy listens on the configured ports" =
      lib.hasInfix "--port 3128" (joined proxyArgs)
      && lib.hasInfix "--model-port 3130" (joined proxyArgs);

    # A fleet that runs on the host has no guest to read the token from, so the
    # operator's file has to reach the proxy as a flag.
    "the proxy reads the token from the operator's file" =
      lib.hasInfix "--model-token-file /etc/crew-sandbox/model-token" (joined proxyArgs);

    # The App ID is public configuration, so it is a flag rather than a secret.
    "the broker names its app id" = lib.hasInfix "--app-id 123" (joined brokerArgs);
    "the broker listens on its own port" = lib.hasInfix "--port 3129" (joined brokerArgs);

    # Each service has one argument: the wrapper, which carries the flags. A
    # hand-built multi-argument list is how a quoting bug gets in.
    "each service runs one program" =
      lib.length proxy.ProgramArguments == 1 && lib.length broker.ProgramArguments == 1;

    # Logs land under the primary user's home, not in /tmp.
    "the proxy logs to the operator's home" =
      lib.hasPrefix "${config.system.primaryUserHome}/Library/Logs" proxy.StandardOutPath;

    # launchd does not create the directory above StandardOutPath, and a job whose
    # parent directory is missing never spawns. Activation has to make it.
    "the log directory is created at activation" =
      lib.hasInfix cfgLogDir config.system.activationScripts.crew-sandbox-logdir.text;

    # Phase 0's power settings. The pinned nix-darwin has options for both, so
    # nothing here runs `pmset` by hand; the assertion reaches the activation text
    # because that, not the option value, is what `systemsetup` is given.
    # nix-darwin wraps the long `systemsetup` line in a line continuation, so the
    # command and its value are asserted separately rather than as one string.
    "the host is told never to sleep" =
      config.power.sleep.computer == "never"
      && config.power.sleep.harddisk == "never"
      && lib.hasInfix "-setComputerSleep" powerScript
      && lib.hasInfix "-setHardDiskSleep" powerScript
      && lib.hasInfix "'never'" powerScript;
    "the host is told to restart after a power failure" =
      config.power.restartAfterPowerFailure == true
      && lib.hasInfix "-setRestartPowerFailure" powerScript
      && lib.hasInfix "'on'" powerScript;

    # A machine's owner wins: `mkDefault` means the module does not fight an
    # existing definition, and `check headless` reports a host that was told to
    # sleep rather than assuming the module's value applied.
    "a consumer's own power setting is not overwritten" =
      consumerPower.config.power.sleep.computer == 15
      && lib.hasInfix "-setComputerSleep" consumerPower.config.system.activationScripts.power.text
      && lib.hasInfix "'15'" consumerPower.config.system.activationScripts.power.text;
    "either power setting can be turned off" =
      noHeadless.config.power.sleep.computer == null
      && noHeadless.config.power.restartAfterPowerFailure == null;

    # Auto-login is opt-in, and opt-in only writes the login-window key. The
    # password file is the operator's, so no password can reach the store.
    "auto-login is off by default" = config.system.defaults.loginwindow.autoLoginUser == null;
    "auto-login without a primary user is refused" = lib.any (
      a: lib.hasInfix "headless.autoLogin needs system.primaryUser" a.message
    ) (lib.filter (a: !a.assertion) noPrimaryUser.config.assertions);
    "auto-login names the primary user when it is on" =
      autoLogin.config.system.defaults.loginwindow.autoLoginUser == "operator"
      && lib.hasInfix "autoLoginUser" loginScript
      && lib.hasInfix "operator" loginScript;
    "auto-login writes no password" = !lib.hasInfix "kcpassword" loginScript;

    # Disabling the module leaves launchd untouched.
    "a disabled module registers no agent" = disabled.config.launchd.user.agents == { };

    # A disabled module sets nothing of the host's own power configuration either.
    "a disabled module leaves the power settings alone" =
      disabled.config.power.sleep.computer == null
      && disabled.config.power.restartAfterPowerFailure == null
      && disabled.config.system.defaults.loginwindow.autoLoginUser == null;

    # An enabled broker with no App ID must warn rather than start a broker that
    # can mint nothing.
    "an unconfigured broker warns" =
      let
        warnHost = mkHost {
          broker.appID = "";
        };
      in
      lib.any (w: lib.hasInfix "broker.appID is empty" w) warnHost.config.warnings;
  };

  failures = lib.filter (name: !expected.${name}) (lib.attrNames expected);
in
if failures != [ ] then
  throw "darwin module is wrong: ${lib.concatStringsSep ", " failures} failed"
else
  pkgs.writeText "crew-sandbox-darwin-check" (
    "darwin module ok:\n" + lib.concatMapStrings (name: "  ${name}\n") (lib.attrNames expected)
  )
