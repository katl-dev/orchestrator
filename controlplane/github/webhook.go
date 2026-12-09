package github

import (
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
)

const (
	maxWebhookBytes = 25 << 20
	deliveryWindow  = 4096
)

// NewWebhook receives signed deliveries for the cache's target repository.
// A nil cache leaves the endpoint unavailable.
func NewWebhook(cache *Cache, secret string, prChanged func()) http.Handler {
	hook := &webhook{cache: cache, secret: []byte(secret), prChanged: prChanged, seen: make(map[string]struct{})}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /webhook", hook.receive)
	return mux
}

type webhook struct {
	cache     *Cache
	secret    []byte
	prChanged func()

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
	PR            webhookItem       `json:"pull_request"`
	CheckRun      webhookChecks     `json:"check_run"`
	CheckSuite    webhookChecks     `json:"check_suite"`
}

func (h *webhook) receive(w http.ResponseWriter, r *http.Request) {
	if h.cache == nil || len(h.secret) == 0 {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	signature, ok := strings.CutPrefix(r.Header.Get("X-Hub-Signature-256"), "sha256=")
	if !ok || len(signature) != sha256.Size*2 {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWebhookBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
		} else {
			w.WriteHeader(http.StatusBadRequest)
		}
		return
	}
	want, err := hex.DecodeString(signature)
	mac := hmac.New(sha256.New, h.secret)
	_, _ = mac.Write(body)
	if err != nil || !hmac.Equal(mac.Sum(nil), want) {
		w.WriteHeader(http.StatusUnauthorized)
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
		h.invalidate(event, payload, repository)
	}
	w.WriteHeader(http.StatusOK)
}

func (h *webhook) invalidate(event string, payload webhookPayload, repository string) {
	var issues, prs []int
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
		prs = appendLocal(prs, payload.PR, repository)
	case "check_run", "check_suite":
		checks := payload.CheckRun
		if event == "check_suite" {
			checks = payload.CheckSuite
		}
		for _, pr := range checks.PRs {
			prs = appendLocal(prs, webhookItem{Number: pr.Number, RepositoryURL: pr.Base.Repo.URL}, repository)
		}
	case "merge_group":
		h.cache.invalidateOpenPRs()
	default:
		return
	}
	if len(issues) != 0 {
		h.cache.invalidateIssues(issues)
	}
	if len(prs) != 0 {
		h.cache.invalidatePRs(prs)
	}
	if (len(prs) != 0 || event == "check_run" || event == "check_suite" || event == "merge_group") && h.prChanged != nil {
		h.prChanged()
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
