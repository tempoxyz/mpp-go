package paymentlifecycle

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The one path that creates a payment: every call of a payment method's
// CreateCredential in the client goes through Lifecycle.CreateCredential,
// which runs only when the lifecycle's create transition allows it.

// createCredentialCalls lists every <receiver>.CreateCredential( call in the
// library, outside tests and comment lines, as "<path from pkg>: <receiver>".
func createCredentialCalls(t *testing.T) []string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)
	call := regexp.MustCompile(`([\w.]+)\.CreateCredential\(`)
	var calls []string
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		for _, line := range strings.Split(string(source), "\n") {
			if trimmed := strings.TrimSpace(line); strings.HasPrefix(trimmed, "//") {
				continue
			}
			for _, match := range call.FindAllStringSubmatch(line, -1) {
				calls = append(calls, filepath.ToSlash(relative)+": "+match[1])
			}
		}
		return nil
	})
	require.NoError(t, err)
	sort.Strings(calls)
	return calls
}

func TestOnlyTheLifecycleExecutorCallsAMethodsCreateCredential(t *testing.T) {
	assert.Equal(t, []string{
		// Flows create their own Credential through the executor.
		"client/transport.go: lifecycle",
		// The executor: the one call of a method's CreateCredential in the client.
		"internal/paymentlifecycle/lifecycle.go: method",
		"mcp/client/client.go: lifecycle",
	}, createCredentialCalls(t))
}
