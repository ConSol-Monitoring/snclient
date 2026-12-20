# SNClient

SNClient (Secure Naemon Client) is a general-purpose monitoring agent for multiple platforms.
It is designed to replace NRPE and NSClient++.
It supports Naemon/Nagios plugins and includes exporters for Prometheus.

## Basic Information

- **Language:** Written in Go.
- **Supported Platforms:** Linux, Windows, FreeBSD, and macOS.
- **Protocols Supported:** Prometheus HTTP(S), NRPE (v2/v4), and the NSCP REST API via HTTP(S).
- **Checks/Plugins:** Includes system checks for CPU,
  memory, disks, network, processes, and services. It can also run external scripts.
  Located in `pkg/snclient/check_*.go`.
- **Documentation:** The official documentation is in `docs/`.
  Use `make docs` to generate the files in `docs/checks/commands/` and `docs/checks/plugins/`.

## Rules

- Write all new or updated documentation and text in STE80 style (80% of the way to ASD-STE100).
  Use plain words, active voice, and one idea per sentence.
  Aim for at most 20 words per instruction and 25 words per descriptive sentence.
  Preserve technical facts, uncertainty, identifiers, commands, and configuration values.
  Keep existing single-line `.ini` descriptions on one line.
- Use `make fmt` instead of `go fmt`.
- Use `make golangci` after making code changes and fix the linter errors.
- Use `make docs` instead of editing `docs/checks/commands/*.md` or `docs/checks/plugins/`.
- Do not create additional Markdown files unless explicitly requested.
- Keep comments short. Do not comment the obvious. Only comment exceptional non-obvious things.
- Avoid duplicate code.
- Existing metrics / performancedata must not change.
- Follow clean code principles. Avoid bad practices such as `goto`.

## Testing

### When to write a test

- Test behavior such as threshold evaluation, check states, performance data, and error handling.
- Before you write a test, name the bug it would catch. If you cannot, skip the test.
- Changes to documentation or formatting alone need no new tests.
- Prefer extending an existing test. Add a table entry if the test already uses a table.

### What to avoid

- Avoid tests that only check whether a function returns a non-nil result.
- Check exact wording only when users or tools rely on it.
- Avoid tests that only confirm a mock returns its configured value.
- Do not use `t.Parallel()`. It makes test output harder to read.

### Integrity

- For bug fixes, write a test that reproduces the failure before you fix the bug.
- Confirm that each new test fails when the logic it checks is wrong.
- Never weaken, skip, or delete a failing test to make the suite pass.
  If you think the test is wrong, explain why and ask before changing it.

### Running tests

- Use `make test` instead of `go test`.
- Use `make racetest` instead of `go test -race`.
- The change is complete when `make citest` passes.
