package validator

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type mockModelTransport func(*http.Request) (*http.Response, error)

func (mock mockModelTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return mock(request)
}

func TestRepairUsesUpgradeContextAndKeepsOnlyValidatedEdits(t *testing.T) {
	const javaPath = "module/src/main/java/fixture/Client.java"
	const committed = "package fixture;\nimport library.Api;\nclass Client { String value() { return Api.old(); } }\n"
	const working = committed + "// An existing user edit\n"
	const parentPOM = `<project xmlns="http://maven.apache.org/POM/4.0.0"><groupId>fixture</groupId><artifactId>parent</artifactId><version>1</version><properties><api.version>1.0</api.version></properties></project>`
	const modulePOM = `<project><parent><groupId>fixture</groupId><artifactId>parent</artifactId><version>1</version></parent><artifactId>client</artifactId><dependencies><dependency><groupId>library</groupId><artifactId>api</artifactId><version>${api.version}</version></dependency></dependencies></project>`
	tests := []struct {
		name       string
		steps      []string
		status     int
		final      string
		buildCount int
	}{
		{"new compiler error leads to successful retry", []string{"intermediate", "current"}, 0, "current", 2},
		{"exhausted repair restores local source edits", []string{"intermediate"}, exitBuildFailed, "old", 1},
		{"unrelated file proposals are rejected", []string{"outside"}, exitBuildFailed, "old", 0},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if output, err := gitCommand(context.Background(), root, "init", "-q").CombinedOutput(); err != nil {
				t.Fatalf("git init: %v\n%s", err, output)
			}
			pom := filepath.Join(root, "pom.xml")
			java := filepath.Join(root, filepath.FromSlash(javaPath))
			writeFixture(t, pom, parentPOM, 0600)
			writeFixture(t, filepath.Join(root, "module", "pom.xml"), modulePOM, 0600)
			writeFixture(t, java, committed, 0640)
			for _, command := range [][]string{{"add", "."}, {"-c", "user.name=Validator Test", "-c", "user.email=validator@example.test", "-c", "commit.gpgSign=false", "commit", "-qm", "Before bump"}} {
				if output, err := gitCommand(context.Background(), root, command...).CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v\n%s", command, err, output)
				}
			}
			bumped := strings.Replace(parentPOM, "<api.version>1.0", "<api.version>2.0", 1)
			writeFixture(t, pom, bumped, 0600)
			writeFixture(t, java, working, 0640)
			wrapper := filepath.Join(root, "mvnw")
			writeFixture(t, wrapper, `#!/bin/sh
[ -z "$BUMP_VALIDATOR_API_KEY" ] && [ -z "$SSC_VALIDATOR_API_KEY" ] || exit 14
[ "$4" = clean ] && [ "$5" = test ] || exit 15
source="$PWD/module/src/main/java/fixture/Client.java"
if grep -F -q 'Api.current()' "$source"; then
  echo '[INFO] BUILD SUCCESS'
  exit 0
fi
if grep -F -q 'Api.intermediate()' "$source"; then symbol=intermediate; else symbol=old; fi
printf '[ERROR] %s:[3,48] cannot find symbol\n' "$source"
printf '[ERROR] %s:[3,48] cannot find symbol\n[ERROR]   symbol: method %s()\n' "$source" "$symbol"
exit 1
`, 0600)
			jdk := t.TempDir()
			writeFixture(t, filepath.Join(jdk, "bin", "javap"), `#!/bin/sh
case "$3" in
  *api-1.0.jar) echo 'public static java.lang.String old();' ;;
  *api-2.0.jar) echo 'public static java.lang.String current();' ;;
esac
`, 0700)
			repository := t.TempDir()
			for _, version := range []string{"1.0", "2.0"} {
				var jar bytes.Buffer
				writer := zip.NewWriter(&jar)
				if _, err := writer.Create("library/Api.class"); err != nil {
					t.Fatal(err)
				}
				if err := writer.Close(); err != nil {
					t.Fatal(err)
				}
				writeFixture(t, filepath.Join(repository, "library", "api", version, "api-"+version+".jar"), jar.String(), 0600)
			}
			outputDir := t.TempDir()
			t.Setenv("TMPDIR", outputDir)
			t.Setenv("JAVA_HOME", jdk)
			t.Setenv("BUMP_VALIDATOR_MODEL", "test-model")
			t.Setenv("BUMP_VALIDATOR_BASE_URL", "http://example.test/v1")
			t.Setenv(modelKey, "test-key")
			t.Setenv(legacyModelKey, "legacy-key")
			calls := 0
			transport := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = transport })
			http.DefaultTransport = mockModelTransport(func(request *http.Request) (*http.Response, error) {
				if request.URL.Path != "/v1/chat/completions" || request.Header.Get("Authorization") != "Bearer test-key" {
					t.Fatal("unexpected model endpoint or authorization")
				}
				var payload struct {
					Messages []struct{ Content string }
				}
				if err := json.NewDecoder(request.Body).Decode(&payload); err != nil || len(payload.Messages) != 2 {
					t.Fatalf("decode model request: %v", err)
				}
				var input repairInput
				if err := json.Unmarshal([]byte(payload.Messages[1].Content), &input); err != nil {
					t.Fatal(err)
				}
				if len(input.Upgrade.Dependencies) != 1 || input.Upgrade.Dependencies[0].Before.Version != "1.0" ||
					input.Upgrade.Dependencies[0].After.Version != "2.0" || !strings.Contains(input.Upgrade.POMDiff, "<api.version>2.0") {
					t.Fatalf("missing inherited dependency version change: %+v", input.Upgrade)
				}
				if len(input.APIDifferences) != 1 || input.APIDifferences[0].Class != "library.Api" ||
					!strings.Contains(strings.Join(input.APIDifferences[0].Removed, "\n"), "old()") ||
					!strings.Contains(strings.Join(input.APIDifferences[0].Added, "\n"), "current()") {
					t.Fatalf("missing API signature change: %+v", input.APIDifferences)
				}
				if calls >= len(test.steps) {
					t.Fatal("unexpected extra model request")
				}
				old := "old"
				if calls > 0 {
					old = test.steps[calls-1]
				}
				if len(input.Files) != 1 || input.Files[0].Path != javaPath || len(input.Files[0].Diagnostics) != 1 ||
					!strings.Contains(input.Files[0].Content, "Api."+old+"()") ||
					!strings.Contains(input.Files[0].Diagnostics[0].Message, "method "+old+"()") {
					t.Fatalf("missing current Java source and compiler error: %+v", input.Files)
				}
				step := test.steps[calls]
				calls++
				path := javaPath
				if step == "outside" {
					path = "pom.xml"
				}
				edit := fmt.Sprintf(`{"edits":[{"path":%q,"old":%q,"new":%q}]}`, path, "Api."+old+"()", "Api."+step+"()")
				response := fmt.Sprintf(`{"choices":[{"message":{"content":%q}}]}`, edit)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(response))}, nil
			})
			project := mavenProject{root: root, pom: pom, wrapper: wrapper, options: []string{"-Dmaven.repo.local=" + repository}}
			var stdout, stderr bytes.Buffer
			status := repairProject(context.Background(), project, "", len(test.steps), &stdout, &stderr)
			if status != test.status || calls != len(test.steps) {
				t.Fatalf("status=%d calls=%d\n%s\n%s", status, calls, &stdout, &stderr)
			}
			actual, err := os.ReadFile(java)
			if err != nil || string(actual) != strings.Replace(working, "Api.old()", "Api."+test.final+"()", 1) {
				t.Fatalf("unexpected final Java source %q, error %v", actual, err)
			}
			actual, err = os.ReadFile(pom)
			if err != nil || string(actual) != bumped {
				t.Fatalf("unexpected final POM %q, error %v", actual, err)
			}
			logs, _ := filepath.Glob(filepath.Join(outputDir, "bump-validator-repair-*", "attempt-*", "build.log"))
			patches, _ := filepath.Glob(filepath.Join(outputDir, "bump-validator-repair-*", "attempt-*", "changes.diff"))
			if len(logs) != test.buildCount || len(patches) != test.buildCount {
				t.Fatalf("expected %d build logs and patches, got %v and %v", test.buildCount, logs, patches)
			}
		})
	}
}

func writeFixture(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}
