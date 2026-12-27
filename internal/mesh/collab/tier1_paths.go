package collab

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"slices"
	"strings"
)

func CheckTier1Paths(ctx context.Context, repo string, paths []string) (bool, string, error) {
	if strings.TrimSpace(repo) == "" || len(paths) == 0 {
		return false, "repo_and_paths_required", errors.New("repo and paths required")
	}
	args := []string{"conflict-check", "--repo", repo, "--json", "--paths"}
	for _, path := range paths {
		if strings.TrimSpace(path) == "" || strings.HasPrefix(path, "-") {
			return false, "invalid_path", errors.New("empty path or option in path list")
		}
		args = append(args, path)
	}
	out, err := exec.CommandContext(ctx, "hg-tier1", args...).Output()
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || strings.TrimSpace(string(out)) == "" {
			return false, "tier1_failed", err
		}
	}
	var result struct {
		Paths     []string          `json:"paths"`
		Conflicts []json.RawMessage `json:"conflicts"`
	}
	if json.Unmarshal(out, &result) != nil || result.Conflicts == nil {
		return false, "tier1_invalid_response", errors.New("invalid tier1 conflict response")
	}
	expected := slices.Clone(paths)
	slices.Sort(expected)
	slices.Sort(result.Paths)
	if !slices.Equal(expected, result.Paths) {
		return false, "tier1_path_mismatch", errors.New("tier1 returned different paths")
	}
	if len(result.Conflicts) != 0 {
		return false, "CONFLICT", nil
	}
	if err != nil {
		return false, "tier1_failed", err
	}
	return true, "CLEAR", nil
}
