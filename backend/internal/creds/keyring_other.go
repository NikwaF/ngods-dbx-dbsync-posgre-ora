//go:build !windows

package creds

import "errors"

var errUnsupported = errors.New("OS keyring helper is currently implemented for Windows; macOS/Linux support coming next")

func setSecret(_, _ string) error         { return errUnsupported }
func getSecret(_ string) (string, bool, error) { return "", false, errUnsupported }
func deleteSecret(_ string) error         { return errUnsupported }
