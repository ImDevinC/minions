package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/google/go-github/v84/github"
)

// ErrWorkflowSubjectMismatch indicates that the published commit has an unexpected message.
var ErrWorkflowSubjectMismatch = errors.New("published commit does not match the saved subject")

// WorkflowPublication contains the saved change description and verification evidence.
type WorkflowPublication struct {
	Evidence string
	Subject  string
	Summary  string
}

// WorkflowRepository resolves the target branch using the App installation for this repository.
func (m *Manager) WorkflowRepository(ctx context.Context, repo string) (string, error) {
	owner, name, ok := parseRepo(repo)
	if !ok || strings.Contains(name, "/") {
		return "", fmt.Errorf("expected GitHub owner/repository")
	}
	token, err := m.WorkflowToken(ctx, repo, "read")
	if err != nil {
		return "", err
	}
	repository, _, err := github.NewClient(nil).WithAuthToken(token).Repositories.Get(ctx, owner, name)
	if err != nil {
		return "", err
	}
	if repository.GetDefaultBranch() == "" {
		return "", fmt.Errorf("repository has no default branch")
	}
	return repository.GetDefaultBranch(), nil
}

// WorkflowToken grants one stage access only to the target repository.
func (m *Manager) WorkflowToken(ctx context.Context, repo, access string) (string, error) {
	owner, name, ok := parseRepo(repo)
	if !ok || strings.Contains(name, "/") {
		return "", fmt.Errorf("expected GitHub owner/repository")
	}
	permissions := &github.InstallationPermissions{Contents: github.String("read")}
	switch access {
	case "read":
	case "push":
		permissions.Contents = github.String("write")
	case "draft":
		permissions.PullRequests = github.String("write")
	case "find-draft":
		permissions.PullRequests = github.String("read")
	case "checks":
		permissions.Checks = github.String("read")
	default:
		return "", fmt.Errorf("invalid workflow access")
	}
	app := github.NewClient(&http.Client{Transport: m.appTransport})
	installation, _, err := app.Apps.FindRepositoryInstallation(ctx, owner, name)
	if err != nil {
		return "", err
	}
	token, _, err := app.Apps.CreateInstallationToken(ctx, installation.GetID(), &github.InstallationTokenOptions{
		Repositories: []string{name}, Permissions: permissions,
	})
	if err != nil {
		return "", err
	}
	if token.GetToken() == "" {
		return "", fmt.Errorf("missing workflow installation token")
	}
	return token.GetToken(), nil
}

// WorkflowDraft returns a matching PR or creates a draft if publication is present.
func (m *Manager) WorkflowDraft(ctx context.Context, repo, target, branch, base, head string, publication *WorkflowPublication) (string, error) {
	access := "find-draft"
	if publication != nil {
		access = "draft"
	}
	token, err := m.WorkflowToken(ctx, repo, access)
	if err != nil {
		return "", err
	}
	owner, name, _ := parseRepo(repo)
	client := github.NewClient(nil).WithAuthToken(token)
	prs, _, err := client.PullRequests.List(ctx, owner, name, &github.PullRequestListOptions{
		Head: owner + ":" + branch, Base: target, State: "all",
	})
	if err != nil {
		return "", err
	}
	if len(prs) != 0 {
		if len(prs) != 1 || prs[0].GetHead().GetSHA() != head {
			return "", fmt.Errorf("existing PR does not match verified head")
		}
		return prs[0].GetHTMLURL(), nil
	}
	if publication == nil {
		return "", nil
	}
	for refName, expected := range map[string]string{"refs/heads/" + target: base, "refs/heads/" + branch: head} {
		ref, _, err := client.Git.GetRef(ctx, owner, name, refName)
		if err != nil {
			return "", err
		}
		if ref.GetObject().GetSHA() != expected {
			return "", fmt.Errorf("branch changed before draft creation")
		}
	}
	commit, _, err := client.Git.GetCommit(ctx, owner, name, head)
	if err != nil {
		return "", err
	}
	if strings.TrimSuffix(commit.GetMessage(), "\n") != publication.Subject {
		return "", ErrWorkflowSubjectMismatch
	}
	pr, _, err := client.PullRequests.Create(ctx, owner, name, &github.NewPullRequest{
		Title: github.String(publication.Subject),
		Head:  github.String(branch), Base: github.String(target), Draft: github.Bool(true),
		Body: github.String("Created by an AI coding agent.\n\n## Summary\n\n" + publication.Summary +
			"\n\n## Verification\n\n" + publication.Evidence + "\n\nReview the changes and GitHub checks before merging."),
	})
	if err != nil {
		return "", err
	}
	return pr.GetHTMLURL(), nil
}

// WorkflowCheckResult reports the conclusion and available details for a failed check.
type WorkflowCheckResult struct {
	Conclusion string
	Link       string
	Name       string
	Reason     string
}

// WorkflowCheck reports the GitHub checks observed on the published revision.
func (m *Manager) WorkflowCheck(ctx context.Context, repo, branch, head string) (WorkflowCheckResult, error) {
	token, err := m.WorkflowToken(ctx, repo, "checks")
	if err != nil {
		return WorkflowCheckResult{}, err
	}
	owner, name, _ := parseRepo(repo)
	client := github.NewClient(nil).WithAuthToken(token)
	ref, _, err := client.Git.GetRef(ctx, owner, name, "refs/heads/"+branch)
	if err != nil {
		return WorkflowCheckResult{}, err
	}
	if ref.GetObject().GetSHA() != head {
		return WorkflowCheckResult{Conclusion: "head_changed"}, nil
	}
	options := &github.ListCheckRunsOptions{Filter: github.String("latest"), ListOptions: github.ListOptions{PerPage: 100}}
	var observed, waiting, passed bool
	for {
		checks, response, err := client.Checks.ListCheckRunsForRef(ctx, owner, name, head, options)
		if err != nil {
			return WorkflowCheckResult{}, err
		}
		for _, check := range checks.CheckRuns {
			if check.GetHeadSHA() != head {
				continue
			}
			observed = true
			conclusion := check.GetConclusion()
			switch {
			case check.GetStatus() != "completed" || conclusion == "":
				waiting = true
			case conclusion == "success":
				passed = true
			case conclusion != "neutral" && conclusion != "skipped":
				return workflowCheckFailure(ctx, client, owner, name, check), nil
			}
		}
		if response.NextPage == 0 {
			break
		}
		options.Page = response.NextPage
	}
	switch {
	case !observed || waiting:
		return WorkflowCheckResult{}, nil
	case passed:
		return WorkflowCheckResult{Conclusion: "success"}, nil
	default:
		return WorkflowCheckResult{Conclusion: "no_checks_passed"}, nil
	}
}

// workflowCheckFailure keeps the result even if GitHub cannot return the annotations.
func workflowCheckFailure(ctx context.Context, client *github.Client, owner, repo string, check *github.CheckRun) WorkflowCheckResult {
	result := WorkflowCheckResult{
		Conclusion: check.GetConclusion(),
		Name:       checkText(check.GetName(), 120),
		Link:       fmt.Sprintf("https://github.com/%s/%s/runs/%d", owner, repo, check.GetID()),
		Reason:     checkText(check.GetOutput().GetTitle(), 300),
	}
	if link, err := url.Parse(check.GetHTMLURL()); err == nil && link.Scheme == "https" && link.Host == "github.com" &&
		link.User == nil && strings.HasPrefix(strings.ToLower(link.Path), strings.ToLower("/"+owner+"/"+repo+"/")) {
		result.Link = link.String()
	}
	if check.GetOutput().GetAnnotationsCount() == 0 {
		return result
	}
	annotationContext, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	annotations, _, err := client.Checks.ListCheckRunAnnotations(annotationContext, owner, repo, check.GetID(), &github.ListOptions{PerPage: 30})
	if err != nil {
		return result
	}
	for _, annotation := range annotations {
		if reason := checkText(annotation.GetMessage(), 300); annotation.GetAnnotationLevel() == "failure" && reason != "" {
			result.Reason = reason
			break
		}
	}
	return result
}

// checkText keeps GitHub diagnostic text on one line and within notification limits.
func checkText(text string, limit int) string {
	text = strings.Join(strings.FieldsFunc(text, func(r rune) bool {
		return unicode.IsSpace(r) || !unicode.IsPrint(r)
	}), " ")
	if len(text) <= limit {
		return text
	}
	end := 0
	for index := range text {
		if index > limit-3 {
			break
		}
		end = index
	}
	return text[:end] + "..."
}
