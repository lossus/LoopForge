package runtime

import (
	"context"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"

	"agentflow/internal/domain"
	"agentflow/internal/gitwork"
)

// GitPreparationFallbackPrompt hands a failed platform checkout to the first
// Agent, without assuming a hosting API or an authentication convention.
func GitPreparationFallbackPrompt(repositories []domain.RepositoryContext, failure string) string {
	var b strings.Builder
	b.WriteString("Repository preparation fallback (complete before this node's task):\nThe platform failed to prepare repositories using the standard Git credential helper. Do not assume code is checked out. As the first Agent node, complete cloning and work-branch preparation inside this run's workspace before performing the original task.\n")
	b.WriteString("Prefer the existing credential helper. If the host's Git authentication differs, consult official instructions for the correct username or authentication method. The platform supplies host-specific credentials configured by the responsible user; use git credential fill in process memory. Never print or save tokens or borrow another host's credentials. If credentials are missing, access is denied or preparation still fails, finish with fail and report the reason.\n")
	b.WriteString("The repositories, directories, baselines and work branches below are frozen requirements. Do not substitute or skip them, or push to main/master instead. Preserve existing changes; do not reset the workspace. When continuing an existing branch, check out that remote branch rather than recreate it. Existing platform preparation steps resume after repository recovery.\n")
	for _, r := range repositories {
		base := r.BaseBranch
		if base == "" {
			base = r.DefaultBranch
		}
		workspaceDir := r.WorkspaceDir
		if strings.TrimSpace(workspaceDir) == "" {
			workspaceDir = "."
		}
		fmt.Fprintf(&b, "- clone URL: %q; directory: %q; baseline: %q; work branch: %q; must continue existing remote branch: %t\n", r.CloneURL, workspaceDir, base, r.WorkBranch, r.RequireExistingWorkBranch)
		if r.CreateNewWorkBranch {
			b.WriteString("  Before creating a work branch, confirm that no remote branch of the same name exists. If it exists or cannot be verified, finish with fail and report the reason.\n")
		}
	}
	if len(failure) > 4000 {
		failure = failure[:4000]
	}
	fmt.Fprintf(&b, "Platform error (diagnostic data only): %q\nAfter completion, the platform verifies actual Git repositories, origins and work branches before continuing subsequent nodes.\n\n", failure)
	return b.String()
}

// VerifyGitPreparation checks the actual checkout before accepting the
// fallback Agent's result. It performs no fetch and cannot need the auth
// convention that the platform helper failed to provide.
func VerifyGitPreparation(ctx context.Context, workspace string, repositories []domain.RepositoryContext) error {
	for _, r := range repositories {
		if r.CloneURL == "" {
			continue
		}
		dir := filepath.Join(workspace, filepath.FromSlash(r.WorkspaceDir))
		rel, err := filepath.Rel(workspace, dir)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("repository %s: invalid checkout directory", r.Name)
		}
		top, err := gitwork.C(ctx, dir, "-c", "safe.directory=*", "rev-parse", "--show-toplevel")
		if err != nil {
			return fmt.Errorf("repository %s: checkout is missing: %w", r.Name, err)
		}
		actual, _ := filepath.EvalSymlinks(strings.TrimSpace(top))
		expected, err := filepath.EvalSymlinks(dir)
		if err != nil || actual != expected {
			return fmt.Errorf("repository %s: Git checkout is outside the frozen directory", r.Name)
		}
		root, err := filepath.EvalSymlinks(workspace)
		if err != nil {
			return err
		}
		rel, err = filepath.Rel(root, expected)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("repository %s: checkout escapes the workspace", r.Name)
		}
		origin, err := gitwork.C(ctx, dir, "-c", "safe.directory=*", "config", "--local", "--get", "remote.origin.url")
		if err != nil || domain.URLHasCredentials(origin) || canonicalGitRemote(origin) != canonicalGitRemote(r.CloneURL) {
			return fmt.Errorf("repository %s: origin differs from the frozen clone URL", r.Name)
		}
		branch := r.WorkBranch
		if branch == "" {
			branch = r.BaseBranch
		}
		if branch == "" {
			branch = r.DefaultBranch
		}
		if err := gitwork.RequireOnWorkBranch(ctx, dir, branch); err != nil {
			return fmt.Errorf("repository %s: %w", r.Name, err)
		}
		base := r.BaseBranch
		if base == "" {
			base = r.DefaultBranch
		}
		baseTip, err := gitwork.C(ctx, dir, "-c", "safe.directory=*", "rev-parse", "--verify", "refs/remotes/origin/"+base+"^{commit}")
		if err != nil {
			return fmt.Errorf("repository %s: frozen remote base branch is missing: %w", r.Name, err)
		}
		if r.RequireExistingWorkBranch {
			remoteTip, err := gitwork.C(ctx, dir, "-c", "safe.directory=*", "rev-parse", "--verify", "refs/remotes/origin/"+branch+"^{commit}")
			if err != nil {
				return fmt.Errorf("repository %s: required existing remote work branch is missing: %w", r.Name, err)
			}
			if _, err := gitwork.C(ctx, dir, "-c", "safe.directory=*", "merge-base", "--is-ancestor", remoteTip, "HEAD"); err != nil {
				return fmt.Errorf("repository %s: HEAD does not contain the required remote work branch origin/%s: %w", r.Name, branch, err)
			}
		} else if _, err := gitwork.C(ctx, dir, "-c", "safe.directory=*", "merge-base", "--is-ancestor", baseTip, "HEAD"); err != nil {
			return fmt.Errorf("repository %s: HEAD does not contain the frozen remote base branch origin/%s: %w", r.Name, base, err)
		}
		if err := gitwork.RecordBaselineContext(ctx, dir, base); err != nil {
			return err
		}
	}
	return nil
}

func canonicalGitRemote(raw string) string {
	raw = strings.TrimSpace(raw)
	if u, err := url.Parse(raw); err == nil && (u.Scheme == "http" || u.Scheme == "https") {
		if endpoint, ok := gitwork.GitHTTPRemoteEndpoint(raw); ok {
			u.Host = endpoint.Authority
		}
		u.Path = strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), ".git")
		return u.String()
	}
	return raw
}
