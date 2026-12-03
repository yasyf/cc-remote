package boat

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
)

const (
	apiBase         = "https://boat.dev/api/v1"
	envKey          = "BOAT_API_KEY"
	keychain        = "/usr/bin/security"
	keychainService = "cc-remote-boat-api-key"
	keychainAccount = "boat"
	keychainMissing = 44
)

func authGuidance() string {
	return fmt.Sprintf("run `boat api-key create cc-remote --preset ci` and store it in Keychain item service %q, account %q (or set %s)", keychainService, keychainAccount, envKey)
}

func resolveToken() (string, error) {
	if value := strings.TrimSpace(os.Getenv(envKey)); value != "" {
		return value, nil
	}
	if runtime.GOOS != "darwin" {
		return "", nil
	}
	out, err := exec.Command(keychain, "find-generic-password", "-s", keychainService, "-a", keychainAccount, "-w").Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == keychainMissing {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading the boat token from the keychain: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}
