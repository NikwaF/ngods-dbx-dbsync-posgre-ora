//go:build linux

package creds

import (
	"bytes"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

const linuxService = "io.ngods.dbsync"

// setSecret stores a secret in the Linux Secret Service (GNOME Keyring / KWallet)
// via libsecret's `secret-tool`, passing the secret strictly over stdin.
func setSecret(target, secret string) error {
	if _, err := exec.LookPath("secret-tool"); err != nil {
		return errors.New("Linux keyring requires 'secret-tool' (install libsecret-tools)")
	}
	cmd := exec.Command(
		"secret-tool", "store",
		"--label", "DB Git Sync ("+target+")",
		"service", linuxService,
		"target", target,
	)
	cmd.Stdin = strings.NewReader(secret)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("linux keyring set failed: %s (%w)", strings.TrimSpace(stderr.String()), err)
	}
	return nil
}

func getSecret(target string) (string, bool, error) {
	if _, err := exec.LookPath("secret-tool"); err != nil {
		return "", false, errors.New("Linux keyring requires 'secret-tool' (install libsecret-tools)")
	}
	cmd := exec.Command("secret-tool", "lookup", "service", linuxService, "target", target)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 && stderr.Len() == 0 {
			return "", false, nil
		}
		if stderr.Len() == 0 && stdout.Len() == 0 {
			return "", false, nil
		}
		return "", false, fmt.Errorf("linux keyring get failed: %s (%w)", strings.TrimSpace(stderr.String()), err)
	}
	if stdout.Len() == 0 {
		return "", false, nil
	}
	return strings.TrimRight(stdout.String(), "\r\n"), true, nil
}

func deleteSecret(target string) error {
	if _, err := exec.LookPath("secret-tool"); err != nil {
		return errors.New("Linux keyring requires 'secret-tool' (install libsecret-tools)")
	}
	cmd := exec.Command("secret-tool", "clear", "service", linuxService, "target", target)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 && stderr.Len() == 0 {
			return nil
		}
		return fmt.Errorf("linux keyring delete failed: %s (%w)", strings.TrimSpace(stderr.String()), err)
	}
	return nil
}
