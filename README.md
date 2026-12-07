# Bump Validator

`bump-validator` checks whether a Maven project builds and passes its tests after a `pom.xml` dependency bump. It runs against the current working tree, including uncommitted changes, and streams Maven's output. Repair mode can use a language model to fix Java compilation errors.

## How it works

```mermaid
flowchart TD
    Start(["Run bump-validator<br/>after updating pom.xml"]) --> Setup["Find the Git root, POM,<br/>and Maven executable"]
    Setup --> Build["Run Maven clean test<br/>on the working tree"]
    Build -->|Pass| Passed(["Exit 0"])
    Build -->|Fail| Eligible{"--repair and Java<br/>compiler errors?"}
    Eligible -->|Yes| Context["Collect Java source, compiler errors,<br/>POM diff, and available API changes"]
    Context --> Model["Request and check exact<br/>Java edits from the model"]
    Model -->|Accepted| Rebuild["Apply edits and<br/>rerun Maven clean test"]
    Model -->|Rejected| Retry{"Attempts left?"}
    Rebuild -->|Pass| Keep(["Verify and keep edits<br/>Exit 0"])
    Rebuild -->|Fail| Retry
    Retry -->|Yes| Eligible
    Retry -->|No| Failed
    Eligible -->|No| Failed(["Restore any repair edits<br/>Exit 1"])
```

Repair uses compiler errors from Java files in the checkout. Each retry uses the latest build log and includes feedback if the previous proposal was rejected.

## Install

From the project root, run `go install ./cmd/bump-validator` with Go 1.22 or later and put the installed binary on your `PATH`. The validator uses Git, the JDK required by the project, and the project's Maven wrapper or a `mvn` installation. It supports Linux and macOS.

## Validate a bump

Run the validator from inside the target Git clone after updating the POM.

```sh
bump-validator
```

The validator prefers the Git root's `pom.xml` so Maven can build all modules in its reactor. If the Git root has no POM, it searches upward from the current directory. To select a specific Maven project or pass Maven options, use `--pom` and `--`.

```sh
bump-validator --pom services/orders/pom.xml -- -Pci
```

Validation runs `mvn clean test` in batch mode. The clean step forces recompilation against the bumped dependency. The exit code works in CI and shell scripts.

| Exit code | Meaning |
|---|---|
| `0` | Maven succeeded |
| `1` | Maven failed and no repair passed validation |
| `2` | A setup, model request, or filesystem error interrupted the run |

## Repair a failed build

Set `BUMP_VALIDATOR_MODEL` to the model name available from your provider and `BUMP_VALIDATOR_API_KEY` to its API key. Repair mode uses the Chat Completions API. For another compatible provider, set `BUMP_VALIDATOR_BASE_URL` to its API base URL, including the version path such as `/v1`. The default is `https://api.openai.com/v1`. Each setting falls back to its `SSC_VALIDATOR_` equivalent when the `BUMP_VALIDATOR_` variable is unset.

```sh
bump-validator --repair
```

The first build always runs `clean test`. If Maven reports compiler errors in Java source files in the checkout, the tool collects those files and diagnostics, the Git diff of changed POMs, and the old and new dependency versions it can resolve from the POMs. It uses `javap` to compare relevant public and protected signatures in the dependency JARs. Missing JARs are requested through Maven using the same repository options. When JARs or signatures are unavailable, the tool uses the POM and compiler context.

The tool compares uncommitted POM changes against `HEAD`. If the POMs have no local changes, it tries the parent of `HEAD` to pick up a committed bump. For multiple commits, choose the last revision before the bump with `--base`.

```sh
bump-validator --repair --base origin/main --max-attempts 3 -- -Pci
```

The configured model receives the compiler errors, affected Java source, POM changes, and available API signatures. The tool applies exact text edits to the Java files identified by Maven and runs `clean test` again. New compiler errors feed the next attempt, up to three proposals by default. A passing build leaves the validated edits in the working tree. If the repair fails, the tool restores the source files it changed, including pre-existing local edits. Maven failures without repairable source diagnostics are reported from the build log.

Repair mode prints an artifacts directory containing the first build log and each attempt's prompt, response, source snapshots, patch diff, and build log when that attempt applied a patch.

## Development

`cmd/bump-validator` contains the executable entry point. The implementation and its tests live in `internal/validator`. Run `go test ./...` from the project root.
