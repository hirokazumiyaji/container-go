package container

import (
	"strings"

	"github.com/hirokazumiyaji/container-go/internal/cli"
)

// Verified against Docker Engine / CLI 29.x (local: 29.7.2).
// Stderr substrings below are matched case-insensitively on CLIError.Stderr.
// Observed wording:
//   - name conflict: "Conflict. The container name \"/x\" is already in use by container …"
//   - image missing: "Error response from daemon: No such image: …"
//   - container missing: "error: no such object: …" (also historically
//     "No such container" / "not found")
const (
	dockerStderrConflict     = "conflict. the container name "
	dockerStderrAlreadyInUse = "already in use"
	dockerStderrName         = "name"
	dockerStderrNoSuchImage  = "no such image:"
	dockerStderrNotFound     = "not found"
	dockerStderrNoSuchObj    = "no such object"
	dockerStderrNoSuchCtr    = "no such container"
	dockerStderrCannotKill   = "cannot kill container: "
)

type dockerContextUnavailableError struct {
	cause  error
	detail string
}

func (e *dockerContextUnavailableError) Error() string {
	return "docker context command unavailable: " + e.detail
}

func (e *dockerContextUnavailableError) Unwrap() error { return e.cause }

type dockerContextInspectError struct {
	*ConfigError
	cause error
}

func (e *dockerContextInspectError) Unwrap() []error { return []error{e.ConfigError, e.cause} }

func isDockerContextUnavailable(err error, stderr string) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(stderr + " " + err.Error())
	return strings.Contains(msg, "unknown command") ||
		strings.Contains(msg, "is not a docker command") ||
		strings.Contains(msg, "unexpected command") ||
		strings.Contains(msg, "not supported") ||
		strings.Contains(msg, "command not found") ||
		strings.Contains(msg, "executable file not found")
}

// imageMissing matches only Docker's image-inspect response. Pull errors
// and arbitrary application output are not local-store absence evidence.
func (dockerEngine) imageMissing(err error) bool {
	return (dockerEngine{}).imageMissingForTarget(err, "")
}

func (dockerEngine) imageMissingForTarget(err error, target string) bool {
	if isContextError(err) {
		return false
	}
	branches := backendCLIErrorBranches(err, "docker")
	if target == "" && ambiguousBranchTargets(branches) {
		return false
	}
	for _, branch := range branches {
		if branch.ctx.operation != "image inspect" || !exactImageTarget(branch, target) {
			continue
		}
		if dockerImageOperationalFailure(branch.stderr) {
			continue
		}
		if hasBranchImageLine(branch, dockerStderrNoSuchImage, branch.ctx.target, true) {
			return true
		}
		if dockerImageMissingStderr(branch) {
			return true
		}
		if dockerImagePlatformMissingStderr(branch) {
			return true
		}
	}
	return false
}

func dockerImageOperationalFailure(stderr string) bool {
	stderr = strings.ToLower(stderr)
	for _, marker := range []string{
		"permission denied", "pull access denied", "access denied", "unauthorized",
		"connection refused", "connection reset", "no such host", "network is unreachable",
		"context deadline exceeded", "i/o timeout",
	} {
		if strings.Contains(stderr, marker) {
			return true
		}
	}
	return false
}

func dockerImageMissingStderr(branch cliErrorBranch) bool {
	allowGenericError := genericErrorWrapperAllowed(branch.ctx.err)
	for _, raw := range splitCLIErrorLines(branch.stderr) {
		line := trimCLIErrorWrapper(raw, branch.ctx.err, allowGenericError)
		lower := strings.ToLower(line)
		if strings.HasPrefix(lower, "manifest unknown:") {
			rest := line[len("manifest unknown:"):]
			if strings.TrimSpace(rest) == "" || cliTargetListExactMatches(rest, branch.ctx.target) {
				return true
			}
			continue
		}
		if lower == "manifest unknown" ||
			strings.Contains(lower, `"code":"manifest_unknown"`) ||
			strings.Contains(lower, `"code": "manifest_unknown"`) {
			return true
		}
		if strings.HasPrefix(lower, "no matching manifest for ") &&
			strings.Contains(lower, " in the manifest list entries") {
			return true
		}
	}
	return false
}

// dockerImagePlatformMissingStderr matches the Docker 29 daemon response
// when the reference exists locally but not for the requested platform:
//
//	image with reference <ref> was found but does not provide the specified platform (<platform>)
//
// The reference and platform must both agree with the command's own target
// and --platform argument. Docker normalizes architecture aliases and the
// amd64 v1 variant before formatting the platform, so the comparison applies
// the same normalization rather than requiring the raw spellings to match.
func dockerImagePlatformMissingStderr(branch cliErrorBranch) bool {
	requested := commandOptionValue(branch.ctx.err.Args, branch.ctx.operation, "--platform")
	if requested == "" {
		return false
	}
	allowGenericError := genericErrorWrapperAllowed(branch.ctx.err)
	for _, raw := range splitCLIErrorLines(branch.stderr) {
		line := trimCLIErrorWrapper(raw, branch.ctx.err, allowGenericError)
		prefix := "image with reference "
		if len(line) < len(prefix) || !strings.EqualFold(line[:len(prefix)], prefix) {
			continue
		}
		rest := line[len(prefix):]
		marker := " was found but does not provide the specified platform ("
		at := indexFoldASCII(rest, marker)
		if at < 0 {
			continue
		}
		reference := rest[:at]
		formatted := rest[at+len(marker):]
		if !strings.HasSuffix(formatted, ")") {
			continue
		}
		reported := formatted[:len(formatted)-1]
		if reported == "" || strings.ContainsAny(reported, " \t\r\n") {
			continue
		}
		if strings.TrimSpace(reference) != branch.ctx.target {
			continue
		}
		if !dockerPlatformSelectorMatchesReported(requested, reported) {
			continue
		}
		return true
	}
	return false
}

// indexFoldASCII locates an ASCII marker without rewriting the source string,
// so the returned byte offset remains safe to slice even when the message
// contains non-ASCII or invalid UTF-8 text.
func indexFoldASCII(s, marker string) int {
	if marker == "" {
		return 0
	}
	for i := 0; i+len(marker) <= len(s); i++ {
		match := true
		for j := 0; j < len(marker); j++ {
			a, b := s[i+j], marker[j]
			if 'A' <= a && a <= 'Z' {
				a += 'a' - 'A'
			}
			if 'A' <= b && b <= 'Z' {
				b += 'a' - 'A'
			}
			if a != b {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

// dockerPlatformSelectorMatchesReported compares the --platform selector we
// passed with the platform Docker formatted in its error. An omitted selector
// component is unconstrained, matching the repository's platform selector
// semantics, while every component named by the selector must be present and
// equal in the reported platform.
func dockerPlatformSelectorMatchesReported(selector, reported string) bool {
	return platformSelectorMatches(
		normalizeDockerPlatformSelector(selector),
		normalizeDockerPlatformSelector(reported),
	)
}

// normalizeDockerPlatformSelector rewrites the architecture aliases, default
// variant spellings, and bare numeric variants Docker's CLI resolves before
// the daemon formats the platform. It returns the input unchanged when it is
// not a platform.
func normalizeDockerPlatformSelector(platform string) string {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(platform)), "/")
	if len(parts) == 0 || len(parts) > 3 {
		return platform
	}
	for _, part := range parts {
		if part == "" {
			return platform
		}
	}
	if len(parts) > 1 {
		switch parts[1] {
		case "x86_64", "x86-64":
			parts[1] = "amd64"
		case "aarch64":
			parts[1] = "arm64"
		case "i386":
			parts[1] = "386"
		case "armhf":
			parts[1] = "arm"
		case "armel":
			parts[1] = "arm"
			if len(parts) == 2 {
				parts = append(parts, "v6")
			}
		}
	}
	if len(parts) == 3 {
		switch parts[1] {
		case "arm":
			if len(parts[2]) == 1 && parts[2][0] >= '5' && parts[2][0] <= '8' {
				parts[2] = "v" + parts[2]
			}
		case "arm64":
			if parts[2] == "8" {
				parts[2] = "v8"
			}
		}
	}
	if len(parts) == 3 && parts[1] == "amd64" && parts[2] == "v1" {
		parts = parts[:2]
	}
	return strings.Join(parts, "/")
}

// nameConflict matches Docker's duplicate container name error on a
// create/run command. A delete or application command containing the same
// words is not evidence that this library lost a name race.
func (dockerEngine) nameConflict(err error) bool {
	return (dockerEngine{}).nameConflictForTarget(err, "")
}

func (dockerEngine) nameConflictForTarget(err error, target string) bool {
	if isContextError(err) {
		return false
	}
	branches := backendCLIErrorBranches(err, "docker")
	if target == "" && ambiguousBranchTargets(branches) {
		return false
	}
	for _, branch := range branches {
		if branch.ctx.operation != "" && branch.ctx.operation != "run" {
			continue
		}
		if !exactBranchTarget(branch, target) {
			continue
		}
		if hasBranchLine(branch, func(line string) bool {
			return dockerNameConflictLine(line, branch.ctx.target)
		}) {
			return true
		}
	}
	return false
}

func dockerNameConflictLine(line, target string) bool {
	line = strings.ToLower(line)
	if strings.Contains(line, "image configuration") {
		return false
	}
	if !strings.HasPrefix(line, dockerStderrConflict) ||
		!strings.Contains(line, dockerStderrAlreadyInUse) {
		return false
	}
	if target == "" {
		return true
	}
	// Docker always renders the conflicting name as the next quoted token.
	// Do not fall back to a substring match: a container named after an
	// unrelated word ("use", "container") appears in the fixed wording of
	// every conflict line and would classify the conflict for the wrong
	// target.
	rest := strings.TrimSpace(strings.TrimPrefix(line, dockerStderrConflict))
	if len(rest) < 2 || rest[0] != '"' {
		return false
	}
	rest = rest[1:]
	if end := strings.IndexByte(rest, '"'); end >= 0 {
		rest = rest[:end]
	}
	return sameDockerContainerName(rest, target)
}

func sameDockerContainerName(got, want string) bool {
	got = strings.TrimPrefix(strings.Trim(strings.TrimSpace(got), `"'`), "/")
	want = strings.TrimPrefix(strings.Trim(strings.TrimSpace(want), `"'`), "/")
	return strings.EqualFold(got, want)
}

// containerMissing matches a CLI failure for an absent container.
func (dockerEngine) containerMissing(err error) bool {
	if isContextError(err) || !cliErrorBelongsTo(err, "docker") {
		return false
	}
	argv, ok := cliCommandParts(err)
	if !ok {
		return false
	}
	command := strings.ToLower(cli.CommandOperation(argv))
	target := commandTarget(argv, command)
	if target == "" {
		return false
	}
	switch command {
	case "inspect":
		return hasCLIErrorLine(err, func(line string) bool {
			if rest, ok := strings.CutPrefix(line, dockerStderrNoSuchObj+":"); ok && cliTargetListMatches(rest, target) {
				return true
			}
			rest, ok := strings.CutPrefix(line, dockerStderrNoSuchCtr+":")
			return ok && cliTargetListMatches(rest, target)
		})
	case "rm", "stop", "start", "restart", "kill", "pause", "unpause", "exec", "logs", "cp":
		if hasCLIErrorLine(err, func(line string) bool {
			rest, ok := strings.CutPrefix(line, dockerStderrNoSuchCtr+":")
			return ok && cliTargetListMatches(rest, target)
		}) {
			return true
		}
		if command == "kill" && hasCLIErrorLine(err, func(line string) bool {
			return dockerKillContainerMissingLine(line, target)
		}) {
			return true
		}
		// Older Docker clients used a target-qualified generic phrase for
		// rm. Keep that narrow fallback; it is not used for exec/logs,
		// whose stderr may be application output.
		if command == "rm" {
			return hasCLIErrorLine(err, func(line string) bool {
				rest, ok := strings.CutPrefix(line, dockerStderrNotFound+":")
				return ok && cliTargetListMatches(strings.TrimSpace(rest), target)
			})
		}
		return false
	}
	return false
}

// dockerKillContainerMissingLine matches Docker 29's kill response for an
// absent container: "cannot kill container: <target>: No such container:
// <target>". Both references must name the operation target so the wording
// cannot classify a kill for another container or another operation.
func dockerKillContainerMissingLine(line, target string) bool {
	rest, ok := strings.CutPrefix(line, dockerStderrCannotKill)
	if !ok {
		return false
	}
	container, rest, ok := strings.Cut(rest, ": ")
	if !ok || !cliTargetListMatches(container, target) {
		return false
	}
	noSuch, ok := strings.CutPrefix(rest, dockerStderrNoSuchCtr+":")
	return ok && cliTargetListMatches(noSuch, target)
}
