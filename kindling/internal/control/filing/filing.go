// Package filing files issues from drafts: what makes a draft fileable, which
// issue already stands for one, placing the issues under epics within their
// capacity, finding what was filed for the repository as a whole, recording what
// blocks what, the epics an issue inherits blockers from, and the filing half of
// splitting a full epic (finding it full, staging the request and applying the
// grouping).
//
// It does not decide when to file or what a source does with the result, it
// does not group the children of an epic, which the split designer does, and it
// reads nothing of the loop but what New is given. It imports issue, store,
// tracker, leaf packages, and never control or a job package.
package filing

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// hub is what filing reads and writes on GitHub.
type hub interface {
	Issue(ctx context.Context, number int) (github.Issue, error)
	Items(ctx context.Context, since time.Time) ([]github.Issue, error)
	SubIssues(ctx context.Context, number int) ([]github.Issue, error)
	IssueGraph(ctx context.Context, number int) (github.Issue, []github.Issue, error)
	BlockedBy(ctx context.Context, number int) ([]github.Issue, error)
	Blocking(ctx context.Context, number int) ([]github.Issue, error)
	ParentOf(i github.Issue) int
	RepositoryOf(i github.Issue) string
	SingleSelectFieldID(ctx context.Context, name, option string) (int64, error)
	CreateIssue(ctx context.Context, title, body string, labels []string, issueType string, fields map[int64]string, milestone int) (github.Issue, error)
	AddIssueFieldOption(ctx context.Context, n int, fieldID int64, value string) error
	AddSubIssue(ctx context.Context, parent int, child int64) error
	ReplaceSubIssue(ctx context.Context, parent int, child github.Issue, oldParent int) error
	AddBlockedBy(ctx context.Context, number int, blocker int64) error
	RemoveBlockedBy(ctx context.Context, number int, blocker int64) error
}

// records is what filing keeps: its registrations and what it saves on the
// home issue's document.
type records interface {
	Load(n int) (issue.Document, error)
	Update(n int, edit func(*issue.Document) bool) (bool, error)
	Edit(n int, edit func(*issue.Document)) error
	EpicSplits() (map[int]*issue.EpicSplit, error)
	FilingBindings(batch store.Batch) (map[string]int, error)
	RegisterFiling(batch store.Batch, endpoints []store.Endpoint) error
	RegisterReplacement(n int, replacement *issue.ReplacementBatch, endpoints []store.Endpoint) error
	RefuseFiling(batch store.Batch) error
	ReleaseFilings(live map[int]bool) error
	FinishFiling(batch store.Batch, verified ...int) ([]int, error)
	JoinEpics(numbers []int) error
}

// Repository keeps the issue standing for each draft key of a batch that has no
// home issue.
type Repository interface {
	Filed() (map[string]int, error)
	Bind(filed map[string]int) error
}

// Deps is what a Filer is built from. The functions are read at each use, since
// what they answer changes while kindling runs.
type Deps struct {
	Config     func() *config.Config
	Log        *slog.Logger
	GitHub     hub
	Repo       func() string // the repository, as owner/name
	Store      records
	Repository Repository

	Self    func() string // the account kindling acts as
	Trusts  func(login string) bool
	Selects func(github.Issue) bool // the issue is one kindling works
	Render  func(login, text string) (string, bool)
	// Recorded reads a blocker the ledger names.
	Recorded func(ctx context.Context, n int) (github.Issue, error)
	// OpenPRs returns the open delivery pull request of each issue.
	OpenPRs func(context.Context) (map[int]*github.PR, error)
	// Display saves an edit to an issue's displays and publishes it.
	Display func(ctx context.Context, n int, edit func(*issue.Document)) error
	Wake    func(n int) // queues an issue for reconciliation
	// ChildLimit is how many sub-issues an epic holds, or zero for GitHub's
	// limit.
	ChildLimit func() int
	// LinkWrites counts the dependency link calls that have completed,
	// including errors.
	LinkWrites *atomic.Uint64
}

// Filer files drafts. It is safe for concurrent use.
type Filer struct {
	config     func() *config.Config
	log        *slog.Logger
	gh         hub
	repo       func() string
	store      records
	review     Repository
	self       func() string
	trusts     func(string) bool
	selects    func(github.Issue) bool
	render     func(string, string) (string, bool)
	recorded   func(context.Context, int) (github.Issue, error)
	openPRs    func(context.Context) (map[int]*github.PR, error)
	display    func(context.Context, int, func(*issue.Document)) error
	wake       func(int)
	childLimit func() int
	writes     *atomic.Uint64

	placementMu  sync.Mutex           // serializes placement and split requests
	splitWaiters map[int]map[int]bool // epic to waiting homes, guarded by placementMu
}

// New returns a Filer. Every field of d must be set.
func New(d Deps) *Filer {
	return &Filer{
		config:     d.Config,
		log:        d.Log,
		gh:         d.GitHub,
		repo:       d.Repo,
		store:      d.Store,
		review:     d.Repository,
		self:       d.Self,
		trusts:     d.Trusts,
		selects:    d.Selects,
		render:     d.Render,
		recorded:   d.Recorded,
		openPRs:    d.OpenPRs,
		display:    d.Display,
		wake:       d.Wake,
		childLimit: d.ChildLimit,
		writes:     d.LinkWrites,
	}
}

// ReadWithSplits runs read and then returns the original ancestry of the splits
// being applied, with no split moving in between. Otherwise a group can attach
// and clear its checkpoint between the two reads.
func (f *Filer) ReadWithSplits(read func()) (map[int]int, error) {
	f.placementMu.Lock()
	defer f.placementMu.Unlock()
	read()
	return SplitParents(f.store)
}

// ReleaseAbandoned releases the filings of homes that are not in live.
func (f *Filer) ReleaseAbandoned(live map[int]bool) error {
	f.placementMu.Lock()
	defer f.placementMu.Unlock()
	return f.store.ReleaseFilings(live)
}
