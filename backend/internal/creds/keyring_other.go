//go:build !windows && !darwin && !linux

package creds

import "errors"

var errUnsupported = errors.New("OS keyring helper is not implemented on this platform (supported: Windows, macOS, Linux)")

func setSecret(_, _ string) error             { return errUnsupported }
func getSecret(_ string) (string, bool, error) { return "", false, errUnsupported }
func deleteSecret(_ string) error              { return errUnsupported }
