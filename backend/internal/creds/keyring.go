package creds

import "fmt"

const servicePrefix = "io.ngods.dbsync/"

// TargetName returns the namespaced OS credential target for a workspace.
func TargetName(workspaceID string) string {
	return servicePrefix + workspaceID
}

// Set stores a fallback DB connection DSN/secret in the OS keyring.
func Set(workspaceID, secret string) error {
	if workspaceID == "" {
		return fmt.Errorf("workspaceId is required")
	}
	return setSecret(TargetName(workspaceID), secret)
}

// Get retrieves a fallback DB connection DSN/secret from the OS keyring.
// Returns ("", false, nil) when no credential is stored.
func Get(workspaceID string) (string, bool, error) {
	if workspaceID == "" {
		return "", false, fmt.Errorf("workspaceId is required")
	}
	return getSecret(TargetName(workspaceID))
}

// Exists checks whether a credential is stored without returning its secret value.
func Exists(workspaceID string) (bool, error) {
	_, ok, err := Get(workspaceID)
	return ok, err
}

// Delete removes the stored fallback credential for a workspace.
func Delete(workspaceID string) error {
	if workspaceID == "" {
		return fmt.Errorf("workspaceId is required")
	}
	return deleteSecret(TargetName(workspaceID))
}
