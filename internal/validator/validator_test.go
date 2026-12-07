package validator

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidatorRunsCleanTestForRootReactor(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("Git is required for this test")
	}
	root := t.TempDir()
	if output, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, output)
	}
	module := filepath.Join(root, "module")
	if err := os.Mkdir(module, 0755); err != nil {
		t.Fatal(err)
	}
	for _, pom := range []string{filepath.Join(root, "pom.xml"), filepath.Join(module, "pom.xml")} {
		if err := os.WriteFile(pom, nil, 0644); err != nil {
			t.Fatal(err)
		}
	}
	wrapper := "#!/bin/sh\n[ -f ./module/pom.xml ] || exit 10\nprintf '%s\\n' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(root, "mvnw"), []byte(wrapper), 0644); err != nil {
		t.Fatal(err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(module); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(cwd); err != nil {
			t.Error(err)
		}
	})
	var stdout, stderr bytes.Buffer
	if status := Run(context.Background(), nil, &stdout, &stderr); status != 0 {
		t.Fatalf("validator exited %d\n%s\n%s", status, &stdout, &stderr)
	}
	if !strings.Contains(stdout.String(), "-f\npom.xml\nclean\ntest\n") {
		t.Fatalf("expected clean test after selecting the root POM, got:\n%s", &stdout)
	}
}
