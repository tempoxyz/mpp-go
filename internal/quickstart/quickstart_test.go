package quickstart_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Build each complete README program as a separate consumer. The SDK's own
// go.sum and the other side's imports must not fill in missing dependencies.
func TestQuickStart(t *testing.T) {
	if testing.Short() || (os.Getenv("GITHUB_ACTIONS") != "true" && os.Getenv("MPP_TEST_QUICKSTART") != "1") {
		t.Skip("set MPP_TEST_QUICKSTART=1 to run go get in fresh modules")
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	readme, err := os.ReadFile(filepath.Join(root, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, side := range []string{"Client", "Server"} {
		t.Run(side, func(t *testing.T) {
			_, section, ok := strings.Cut(string(readme), "### "+side+"\n")
			if !ok {
				t.Fatal("missing quickstart heading")
			}
			section, _, _ = strings.Cut(section, "\n##")
			_, block, ok := strings.Cut(section, "```go\n")
			source, _, closed := strings.Cut(block, "\n```")
			if !ok || !closed || !strings.HasPrefix(source, "package main\n") {
				t.Fatal("missing complete Go program")
			}
			dir := t.TempDir()
			run := func(args ...string) {
				t.Helper()
				cmd := exec.CommandContext(t.Context(), "go", args...)
				cmd.Dir = dir
				cmd.Env = append(cmd.Environ(), "GOWORK=off")
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("go %v: %v\n%s", args, err, out)
				}
			}
			const sdk = "github.com/tempoxyz/mpp-go"
			run("mod", "init", "example.com/quickstart")
			run("mod", "edit", "-replace="+sdk+"="+root)
			run("get", sdk+"/pkg/tempo/"+strings.ToLower(side)+"@v0.0.0")
			if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(source), 0600); err != nil {
				t.Fatal(err)
			}
			run("build", "-mod=readonly", ".")
		})
	}
}

// The README states the minimum Go version, the go line in go.mod.
func TestReadmeGoVersion(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	mod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	version := ""
	for line := range strings.Lines(string(mod)) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "go "); ok {
			version = v
			break
		}
	}
	if version == "" {
		t.Fatal("go.mod has no go line")
	}
	readme, err := os.ReadFile(filepath.Join(root, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "Requires Go " + version + " or later."; !strings.Contains(string(readme), want) {
		t.Fatalf("README.md does not say %q", want)
	}
}
