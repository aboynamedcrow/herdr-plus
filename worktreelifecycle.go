package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type branchPull struct {
	Number int    `json:"number"`
	State  string `json:"state"`
	Head   string `json:"headRefOid"`
	Base   string `json:"baseRefName"`
}

// GitHub search returns at most 1,000 results for one query.
const pullSearchLimit = 1000

// One search for 140 branches took 5 seconds, so 100 leaves room in the timeout.
const pullSearchBranches = 100

type pullRow struct {
	branchPull
	Branch string `json:"headRefName"`
}

func listPulls(repo string, limit int, filter ...string) ([]pullRow, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	args := append([]string{"pr", "list", "--state", "all", "--limit", fmt.Sprint(limit),
		"--json", "number,state,headRefOid,baseRefName,headRefName"}, filter...)
	cmd := exec.CommandContext(ctx, "gh", args...)
	cmd.Dir = repo
	cmd.Env = ensureGitEnv()
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	var rows []pullRow
	// A full page can hide rows, so it does not count as an answer.
	if err != nil || json.Unmarshal(out, &rows) != nil || len(rows) >= limit {
		return nil, false
	}
	return rows, true
}

// A failed lookup is not proof that work has finished.
func newestPull(rows []pullRow, ok bool) branchPull {
	if !ok || len(rows) >= 50 {
		return branchPull{State: "UNKNOWN"}
	}
	newest := branchPull{State: "NONE"}
	for _, row := range rows {
		if row.Number <= 0 || (row.State != "OPEN" && row.State != "MERGED" && row.State != "CLOSED") {
			return branchPull{State: "UNKNOWN"}
		}
		if row.State == "OPEN" {
			return row.branchPull
		}
		if row.Number > newest.Number {
			newest = row.branchPull
		}
	}
	return newest
}

var policyPullRequest = func(repo, branch string) branchPull {
	rows, ok := listPulls(repo, 50, "--head", branch)
	return newestPull(rows, ok)
}

// policyPullSearch looks up many branches with one request. One gh process for
// each branch makes the plan of an issue with 100 branches outlast its caller.
var policyPullSearch = func(repo string, branches []string) map[string]branchPull {
	terms := make([]string, len(branches))
	for i, branch := range branches {
		terms[i] = `head:"` + branch + `"`
	}
	rows, ok := listPulls(repo, pullSearchLimit, "--search", strings.Join(terms, " "))
	// Search can match more than the exact names, so each row needs its own branch.
	byBranch := map[string][]pullRow{}
	for _, row := range rows {
		byBranch[row.Branch] = append(byBranch[row.Branch], row)
	}
	pulls := map[string]branchPull{}
	for _, branch := range branches {
		pulls[branch] = newestPull(byBranch[branch], ok)
	}
	return pulls
}

func policyPullRequests(repo string, branches []string) map[string]branchPull {
	pulls := map[string]branchPull{}
	var search []string
	for _, branch := range branches {
		// Git permits a double quote in a branch name. Search syntax does not.
		if len(branches) == 1 || strings.Contains(branch, `"`) {
			pulls[branch] = policyPullRequest(repo, branch)
		} else {
			search = append(search, branch)
		}
	}
	sort.Strings(search)
	for len(search) > 0 {
		n := min(len(search), pullSearchBranches)
		for branch, pull := range policyPullSearch(repo, search[:n]) {
			pulls[branch] = pull
		}
		search = search[n:]
	}
	return pulls
}

func policyRemoteHeads(repo string) (map[string]string, error) {
	out, err := ensureGit(repo, 30*time.Second, "ls-remote", "--heads", "origin")
	if err != nil {
		return nil, err
	}
	heads := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		oid, ref, ok := strings.Cut(line, "\t")
		if !ok || !isObjectID(oid) || !strings.HasPrefix(ref, "refs/heads/") {
			return nil, fmt.Errorf("invalid remote branch inventory")
		}
		heads[strings.TrimPrefix(ref, "refs/heads/")] = oid
	}
	return heads, nil
}

func describeChoice(c *worktreeChoice, pr branchPull) bool {
	c.PRState = pr.State
	c.PRHead = pr.Head
	c.PRBase = pr.Base
	c.Action = "check out branch"
	if c.Checkout {
		c.Action = "open checkout"
	}
	if c.Source == "remote" {
		c.Action = "restore remote branch"
	}
	c.Recommended = true
	if c.Checkout {
		status, err := ensureGit(c.Path, 10*time.Second, "status", "--porcelain", "--untracked-files=all")
		if err != nil {
			c.WorkState = "UNKNOWN"
		} else if len(status) != 0 {
			c.WorkState = "dirty"
		} else {
			c.WorkState = "clean"
		}
	} else {
		c.WorkState = "no checkout"
	}
	if pr.State != "MERGED" {
		return false
	}
	if pr.Head != c.StartCommit || c.WorkState == "dirty" || c.WorkState == "UNKNOWN" {
		c.Action = "continue later work"
		return false
	}
	c.Action = "inspect merged work"
	c.Recommended = false
	return true
}

func unusedPolicyBranch(prefix, name, issue string, limit int, root string, occupied map[string]string) (string, error) {
	for n := 1; n < 10000; n++ {
		suffix := ""
		if n > 1 {
			suffix = fmt.Sprintf("-%d", n)
		}
		branch, err := policyBranch(prefix, name, issue, limit-len(suffix))
		if err != nil {
			return "", err
		}
		branch += suffix
		if _, exists := occupied[branch]; exists {
			continue
		}
		path := filepath.Join(root, strings.ReplaceAll(branch, "/", "--"))
		if _, err := os.Lstat(path); err == nil {
			continue
		} else if !os.IsNotExist(err) {
			return "", err
		}
		return branch, nil
	}
	return "", fmt.Errorf("no unused branch name; choose another title")
}
