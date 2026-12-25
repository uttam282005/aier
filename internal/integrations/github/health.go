package github

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// RepoHealth summarizes whether a target repository is safely configured for aier.
type RepoHealth struct {
	Repository           string
	DefaultBranch        string
	AutoMergeEnabled     bool
	BranchProtected      bool
	RequiredChecks       []string
	WorkflowFilesChecked int
	UnscopedWorkflows    []string // workflow paths without explicit `permissions:`
	ProtectionCheckNote  string   // populated when protection cannot be read (e.g. 403/404)
}

// CheckRepo inspects auto-merge, default-branch required checks, and workflow
// least-privilege declarations on repo ("owner/name").
func (a *App) CheckRepo(ctx context.Context, repo string) (RepoHealth, error) {
	var r struct {
		DefaultBranch  string `json:"default_branch"`
		AllowAutoMerge bool   `json:"allow_auto_merge"`
	}
	if err := a.rest(ctx, http.MethodGet, "/repos/"+repo, nil, &r); err != nil {
		return RepoHealth{}, err
	}
	h := RepoHealth{
		Repository:       repo,
		DefaultBranch:    r.DefaultBranch,
		AutoMergeEnabled: r.AllowAutoMerge,
	}

	var prot struct {
		RequiredStatusChecks *struct {
			Contexts []string `json:"contexts"`
		} `json:"required_status_checks"`
	}
	if err := a.rest(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/branches/%s/protection", repo, r.DefaultBranch), nil, &prot); err != nil {
		if ae, ok := errors.AsType[*apiError](err); ok && (ae.Code == http.StatusNotFound || ae.Code == http.StatusForbidden) {
			h.ProtectionCheckNote = fmt.Sprintf("could not confirm branch protection (%s); verify required CI checks on %s", ae.Status, r.DefaultBranch)
		} else {
			return h, err
		}
	} else {
		h.BranchProtected = true
		if prot.RequiredStatusChecks != nil {
			h.RequiredChecks = prot.RequiredStatusChecks.Contexts
		}
	}

	var files []struct {
		Name string `json:"name"`
		Path string `json:"path"`
		Type string `json:"type"`
	}
	if err := a.rest(ctx, http.MethodGet, "/repos/"+repo+"/contents/.github/workflows", nil, &files); err == nil {
		for _, f := range files {
			if f.Type != "file" || (!strings.HasSuffix(f.Name, ".yml") && !strings.HasSuffix(f.Name, ".yaml")) {
				continue
			}
			var blob struct {
				Content  string `json:"content"`
				Encoding string `json:"encoding"`
			}
			if err := a.rest(ctx, http.MethodGet, "/repos/"+repo+"/contents/"+f.Path, nil, &blob); err != nil || blob.Encoding != "base64" {
				continue
			}
			decoded, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(blob.Content, "\n", ""))
			if err != nil {
				continue
			}
			h.WorkflowFilesChecked++
			if !strings.Contains(string(decoded), "\npermissions:") && !strings.HasPrefix(string(decoded), "permissions:") {
				h.UnscopedWorkflows = append(h.UnscopedWorkflows, f.Path)
			}
		}
	}
	return h, nil
}
