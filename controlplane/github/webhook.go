package github

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	maxWebhookBytes = 25 << 20
	deliveryWindow  = 4096

	// GitHub stops waiting for a webhook response after 10 seconds.
	webhookBodyDeadline = 10 * time.Second
	// Bound the total payload bytes awaiting verification to eight deliveries (200 MiB).
	maxUnverifiedBodies = 8
)

// WebhookCallbacks wake consumers after a signed delivery invalidates the cache.
type WebhookCallbacks struct {
	PRChanged    func()
	BranchPushed func(branch string)
	PullRequest  func(headBranch string)
	MergeGroup   func(context.Context)
	WorkflowRun  func(context.Context)
}

// NewWebhook receives signed deliveries for the cache's target repository.
// A nil cache leaves the endpoint unavailable.
func NewWebhook(cache *Cache, secret string, callbacks WebhookCallbacks) http.Handler {
	return newWebhook(cache, secret, callbacks, webhookBodyDeadline, maxUnverifiedBodies)
}

func newWebhook(cache *Cache, secret string, callbacks WebhookCallbacks, deadline time.Duration, slots int) http.Handler {
	hook := &webhook{
		cache:        cache,
		secret:       []byte(secret),
		callbacks:    callbacks,
		bodyDeadline: deadline,
		unverified:   make(chan struct{}, slots),
		seen:         make(map[string]struct{}),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /webhook", hook.receive)
	return mux
}

type webhook struct {
	cache        *Cache
	secret       []byte
	callbacks    WebhookCallbacks
	bodyDeadline time.Duration
	unverified   chan struct{}

	mu         sync.Mutex
	seen       map[string]struct{}
	deliveries [deliveryWindow]string
	next       int
}

func (h *webhook) duplicate(guid string) bool {
	// A replay after eviction or restart can cause another idempotent requeue.
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.seen[guid]; ok {
		return true
	}
	delete(h.seen, h.deliveries[h.next])
	h.seen[guid] = struct{}{}
	h.deliveries[h.next] = guid
	h.next = (h.next + 1) % deliveryWindow
	return false
}

type webhookItem struct {
	Number        int
	RepositoryURL string `json:"repository_url"`
}

type webhookRepository struct {
	FullName string `json:"full_name"`
}

type webhookChecks struct {
	HeadBranch string `json:"head_branch"`
	CheckSuite struct {
		HeadBranch string `json:"head_branch"`
	} `json:"check_suite"`
	PRs []struct {
		Number int
		Base   struct{ Repo struct{ URL string } }
	} `json:"pull_requests"`
}

type webhookPayload struct {
	Repository    webhookRepository
	Issue         webhookItem
	ParentIssue   webhookItem       `json:"parent_issue"`
	ParentRepo    webhookRepository `json:"parent_issue_repo"`
	SubIssue      webhookItem       `json:"sub_issue"`
	BlockedIssue  webhookItem       `json:"blocked_issue"`
	BlockingIssue webhookItem       `json:"blocking_issue"`
	PR            struct {
		webhookItem
		Head struct{ Ref string }
	} `json:"pull_request"`
	CheckRun   webhookChecks `json:"check_run"`
	CheckSuite webhookChecks `json:"check_suite"`
	Ref        string
}

func (h *webhook) receive(w http.ResponseWriter, r *http.Request) {
	if h.cache == nil || len(h.secret) == 0 {
		refuseWebhookBody(w, http.StatusServiceUnavailable)
		return
	}
	signature, ok := strings.CutPrefix(r.Header.Get("X-Hub-Signature-256"), "sha256=")
	if !ok || len(signature) != sha256.Size*2 {
		refuseWebhookBody(w, http.StatusUnauthorized)
		return
	}
	body, ok := h.readSignedBody(w, r, signature)
	if !ok {
		return
	}

	event := r.Header.Get("X-GitHub-Event")
	if event == "ping" {
		w.WriteHeader(http.StatusOK)
		return
	}
	var payload webhookPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	repository := h.cache.client.owner + "/" + h.cache.client.repo
	if !strings.EqualFold(payload.Repository.FullName, repository) {
		w.WriteHeader(http.StatusOK)
		return
	}
	guid := r.Header.Get("X-GitHub-Delivery")
	if guid == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if !h.duplicate(guid) {
		h.invalidate(r.Context(), event, payload, repository)
	}
	w.WriteHeader(http.StatusOK)
}

func refuseWebhookBody(w http.ResponseWriter, status int) {
	// Prevent net/http from waiting on the unread body when it sends the refusal and closes.
	w.Header().Set("Connection", "close")
	_ = http.NewResponseController(w).SetReadDeadline(time.Now())
	w.WriteHeader(status)
}

func (h *webhook) readSignedBody(w http.ResponseWriter, r *http.Request, signature string) ([]byte, bool) {
	select {
	case h.unverified <- struct{}{}:
		defer func() { <-h.unverified }()
	default:
		refuseWebhookBody(w, http.StatusServiceUnavailable)
		return nil, false
	}
	controller := http.NewResponseController(w)
	if err := controller.SetReadDeadline(time.Now().Add(h.bodyDeadline)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		refuseWebhookBody(w, http.StatusInternalServerError)
		return nil, false
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWebhookBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
		} else {
			refuseWebhookBody(w, http.StatusBadRequest)
		}
		return nil, false
	}
	want, err := hex.DecodeString(signature)
	mac := hmac.New(sha256.New, h.secret)
	_, _ = mac.Write(body)
	if err != nil || !hmac.Equal(mac.Sum(nil), want) {
		w.WriteHeader(http.StatusUnauthorized)
		return nil, false
	}
	// Clear the body deadline so it cannot affect a subsequent keep-alive request.
	_ = controller.SetReadDeadline(time.Time{})
	return body, true
}

func (h *webhook) invalidate(ctx context.Context, event string, payload webhookPayload, repository string) {
	var issues, prs []int
	var headBranch string
	switch event {
	case "issues", "issue_comment":
		issues = appendLocal(issues, payload.Issue, repository)
	case "sub_issues":
		if payload.ParentRepo.FullName == "" || strings.EqualFold(payload.ParentRepo.FullName, repository) {
			issues = appendLocal(issues, payload.ParentIssue, repository)
		}
		issues = appendLocal(issues, payload.SubIssue, repository)
	case "issue_dependencies":
		issues = appendLocal(issues, payload.BlockedIssue, repository)
		issues = appendLocal(issues, payload.BlockingIssue, repository)
	case "pull_request", "pull_request_review", "pull_request_review_comment":
		prs = appendLocal(prs, payload.PR.webhookItem, repository)
		if event == "pull_request" && len(prs) != 0 {
			headBranch = payload.PR.Head.Ref
		}
	case "check_run", "check_suite":
		checks := payload.CheckRun
		headBranch = checks.CheckSuite.HeadBranch
		if event == "check_suite" {
			checks = payload.CheckSuite
			headBranch = checks.HeadBranch
		}
		for _, pr := range checks.PRs {
			prs = appendLocal(prs, webhookItem{Number: pr.Number, RepositoryURL: pr.Base.Repo.URL}, repository)
		}
	case "merge_group":
		h.cache.invalidateOpenPRs()
		if h.callbacks.MergeGroup != nil {
			h.callbacks.MergeGroup(ctx)
		}
	case "workflow_run":
		if h.callbacks.WorkflowRun != nil {
			h.callbacks.WorkflowRun(ctx)
		}
		return
	case "push":
		// A move of a branch may change a pull request's head. The delivery
		// only prompts a fresh read and a requeue; it records nothing about
		// who moved the branch. Attempt refs are no branch.
		branch, ok := strings.CutPrefix(payload.Ref, "refs/heads/")
		if !ok || branch == "" {
			return
		}
		h.cache.invalidateOpenPRs()
		if h.callbacks.BranchPushed != nil {
			h.callbacks.BranchPushed(branch)
		}
	default:
		return
	}
	if len(issues) != 0 {
		h.cache.invalidateIssues(issues)
	}
	if len(prs) != 0 {
		h.cache.invalidatePRs(prs)
	}
	if headBranch != "" && h.callbacks.PullRequest != nil {
		h.callbacks.PullRequest(headBranch)
	}
	if (len(prs) != 0 || event == "check_run" || event == "check_suite" || event == "merge_group" || event == "push") && h.callbacks.PRChanged != nil {
		h.callbacks.PRChanged()
	}
}

func appendLocal(numbers []int, item webhookItem, repository string) []int {
	if item.Number <= 0 || slices.Contains(numbers, item.Number) {
		return numbers
	}
	if item.RepositoryURL != "" && !strings.HasSuffix(strings.ToLower(item.RepositoryURL), "/repos/"+strings.ToLower(repository)) {
		return numbers
	}
	return append(numbers, item.Number)
}
