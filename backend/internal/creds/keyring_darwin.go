//go:build darwin

package creds

import (
	"bytes"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

const macOSAccount = "dbsync-dbx"

// setSecret stores a generic password in macOS Keychain via `security -i`
// so the secret value is fed over stdin instead of process argv.
func setSecret(target, secret string) error {
	if _, err := exec.LookPath("security"); err != nil {
		return fmt.Errorf("macOS security CLI not found: %w", err)
	}
	if strings.ContainsAny(secret, "\r\n") {
		return errors.New("credential secret must not contain newlines on macOS Keychain CLI")
	}
	line := fmt.Sprintf(
		"add-generic-password -U -a %s -s %s -w %s\n",
		quoteSecurityArg(macOSAccount),
		quoteSecurityArg(target),
		quoteSecurityArg(secret),
	)
	cmd := exec.Command("security", "-i")
	cmd.Stdin = strings.NewReader(line)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("macOS keychain set failed: %s (%w)", strings.TrimSpace(stderr.String()), err)
	}
	return nil
}

func getSecret(target string) (string, bool, error) {
	if _, err := exec.LookPath("security"); err != nil {
		return "", false, fmt.Errorf("macOS security CLI not found: %w", err)
	}
	cmd := exec.Command("security", "find-generic-password", "-a", macOSAccount, "-s", target, "-w")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 44 {
			return "", false, nil
		}
		msg := strings.ToLower(stderr.String())
		if strings.Contains(msg, "could not be found") {
			return "", false, nil
		}
		return "", false, fmt.Errorf("macOS keychain get failed: %s (%w)", strings.TrimSpace(stderr.String()), err)
	}
	return strings.TrimRight(stdout.String(), "\r\n"), true, nil
}

func deleteSecret(target string) error {
	if _, err := exec.LookPath("security"); err != nil {
		return fmt.Errorf("macOS security CLI not found: %w", err)
	}
	cmd := exec.Command("security", "delete-generic-password", "-a", macOSAccount, "-s", target)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 44 {
			return nil
		}
		msg := strings.ToLower(stderr.String())
		if strings.Contains(msg, "could not be found") {
			return nil
		}
		return fmt.Errorf("macOS keychain delete failed: %s (%w)", strings.TrimSpace(stderr.String()), err)
	}
	return nil
}

func quoteSecurityArg(s string) string {
	escaped := strings.ReplaceAll(s, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	return `"` + escaped + `"`
}
