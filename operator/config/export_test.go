package config

import "testing"

// SetServiceAccountNamespaceFileForTest overrides the service account namespace
// file path for the duration of the test.
func SetServiceAccountNamespaceFileForTest(t *testing.T, path string) {
	t.Helper()
	orig := serviceAccountNamespaceFile
	serviceAccountNamespaceFile = path
	t.Cleanup(func() { serviceAccountNamespaceFile = orig })
}
