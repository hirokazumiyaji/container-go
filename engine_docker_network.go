package container

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/hirokazumiyaji/container-go/internal/domain"
	"github.com/hirokazumiyaji/container-go/internal/strictjson"
)

// dockerNetworkInspect mirrors the Docker network inspect fields this
// library reads for managed network lifecycle operations.
type dockerNetworkInspect struct {
	ID         strictjson.NonNull[string] `json:"Id"`
	Name       string                     `json:"Name"`
	Created    string                     `json:"Created"`
	Labels     map[string]string          `json:"Labels"`
	Containers map[string]json.RawMessage `json:"Containers"`
}

// networkCreateArgs builds the Docker network create argv. Labels are sorted
// so the command is deterministic and the managed ownership labels are
// written atomically with the network.
func (dockerEngine) networkCreateArgs(name string, labels map[string]string) []string {
	args := []string{"network", "create"}
	for _, key := range sortedKeys(labels) {
		args = append(args, "--label", key+"="+labels[key])
	}
	return append(args, name)
}

func (dockerEngine) parseNetworkID(stdout []byte) string {
	id := strings.TrimSpace(string(stdout))
	if !domain.IsImmutableContainerID(id) {
		return ""
	}
	return id
}

func (dockerEngine) networkInspectArgs(target string) []string {
	return []string{"network", "inspect", target}
}

// networkListArgs lists full network IDs by managed label. The creation
// label is verified from inspect before deletion.
func (dockerEngine) networkListArgs() []string {
	return []string{
		"network", "ls", "--no-trunc", "--format", "{{.ID}}",
		"--filter", "label=" + managedLabel + "=true",
	}
}

// networkContainerReferencesArgs asks Docker for containers referencing the
// network. The name filter matches created containers whose network endpoint
// is not attached yet; filtering by network ID would miss those containers.
func (dockerEngine) networkContainerReferencesArgs(name string) []string {
	return []string{
		"ps", "--all", "--no-trunc", "--format", "{{.ID}}",
		"--filter", "network=" + name,
	}
}

func (dockerEngine) networkRemoveArgs(id string) []string {
	return []string{"network", "rm", id}
}

// parseNetworkInspect returns the one network that matches target by exact
// immutable ID or logical name. A network inspect result must carry a valid
// immutable ID; when the caller addressed the network by ID and the response
// omitted the field, that requested ID is the verified identity.
func (dockerEngine) parseNetworkInspect(data []byte, target string) (*engineNetworkInfo, error) {
	if strings.TrimSpace(target) == "" {
		return nil, errors.New("docker network inspect requires a non-empty network name")
	}
	entries, err := strictjson.Array[dockerNetworkInspect](data, []string{"Id"})
	if err != nil {
		return nil, fmt.Errorf("decode Docker network inspect output: %w", err)
	}
	var match *dockerNetworkInspect
	for i := range entries {
		entry := &entries[i]
		id := strings.TrimSpace(entry.ID.Value)
		name := strings.TrimSpace(entry.Name)
		matched := id == target || name == target ||
			(id == "" && domain.IsImmutableContainerID(target) && len(entries) == 1)
		if !matched {
			continue
		}
		if match != nil {
			return nil, fmt.Errorf("docker network inspect returned duplicate entries for %q", target)
		}
		match = entry
	}
	if match == nil {
		return nil, fmt.Errorf("docker network %q missing from inspect output", target)
	}
	id := strings.TrimSpace(match.ID.Value)
	if id == "" && domain.IsImmutableContainerID(target) {
		id = target
	}
	if !domain.IsImmutableContainerID(id) {
		return nil, fmt.Errorf("docker network %q inspect returned no valid immutable network ID", target)
	}
	name := strings.TrimSpace(match.Name)
	if name == "" && !domain.IsImmutableContainerID(target) {
		name = target
	}
	return &engineNetworkInfo{
		id:                 id,
		name:               name,
		labels:             match.Labels,
		createdAt:          parseInspectTime(match.Created),
		attachedContainers: len(match.Containers),
	}, nil
}

// networkMissing matches Docker's absence wording only for network inspect
// and remove commands that name the same target.
func (dockerEngine) networkMissing(err error) bool {
	if isContextError(err) {
		return false
	}
	for _, branch := range backendCLIErrorBranches(err, "docker") {
		switch branch.ctx.operation {
		case "network inspect", "network rm", "network remove":
		default:
			continue
		}
		target := strings.TrimSpace(branch.ctx.target)
		if target == "" {
			continue
		}
		if hasBranchLine(branch, func(line string) bool {
			if rest, ok := strings.CutPrefix(line, "no such network:"); ok {
				return cliTargetListMatches(rest, target)
			}
			rest, ok := strings.CutPrefix(line, "network ")
			if !ok {
				return false
			}
			missing, ok := strings.CutSuffix(rest, " not found")
			missing = strings.Trim(strings.TrimSpace(missing), `"'`)
			return ok && strings.EqualFold(missing, target)
		}) {
			return true
		}
	}
	return false
}

// networkInUse matches Docker's refusal to remove a network that still has
// attached endpoints. The target check is unnecessary beyond the command
// branch: the daemon only reports this for the network being removed.
func (dockerEngine) networkInUse(err error) bool {
	if isContextError(err) {
		return false
	}
	for _, branch := range backendCLIErrorBranches(err, "docker") {
		if branch.ctx.operation != "network rm" && branch.ctx.operation != "network remove" {
			continue
		}
		if hasBranchLine(branch, func(line string) bool {
			return strings.Contains(line, "has active endpoints")
		}) {
			return true
		}
	}
	return false
}
