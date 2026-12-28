package config

import "slices"

// The roles kindling runs. Reviewers, the checker and the rechecker prefer
// a model family other than that of whoever wrote the head.
const (
	RoleScout            = "scout"
	RoleArchitecture     = "architecture"
	RoleImplementer      = "implementer"
	RoleReviewer         = "reviewer"
	RoleDesignReviewer   = "design-reviewer"
	RoleRiskyReviewer    = "risky-change-reviewer"
	RoleChecker          = "checker"
	RolePlanner          = "planner"      // plans an issue before its first implementer attempt
	RoleResolver         = "resolver"     // resolves rebase conflicts mechanically
	RoleFixer            = "fixer"        // fixes a rebase or design change that fails checks
	RoleRiskJudge        = "risk-judge"   // decides whether a head needs the risky-change reviewer
	RoleRechecker        = "rechecker"    // judges whether a review still holds after a mechanical rebase
	RoleDesigner         = "designer"     // writes a design issue's change in place of the implementer
	RoleInvestigator     = "investigator" // writes a spike's report and its follow-ups
	RoleTriager          = "triager"      // decides what unblocks an issue that cannot proceed
	RoleRequirementJudge = "requirement-judge"
	RoleDiagnoser        = "diagnoser" // finds why an issue is about to become Action needed
)

// Declaration holds the fixed facts about a role, shared by configuration and
// control. A templated role takes its result schema from the template.
type Declaration struct {
	Name            string
	Instructions    string // stem of the embedded instruction file
	Template        string
	Optional        bool
	Writes          bool
	Reviews         bool
	Mechanical      bool
	ReadsReferences bool

	// Deliberate duplication: roles/format.go checks the template's web and
	// differ_from_author flags. Judges guards Kindling's runtime settings.
	// Revisit deriving this fact from template metadata if it misses another
	// judging role.
	Judges         bool
	SpansFamilies  bool
	FailuresExempt bool   // does not contribute to an issue's harness failure streak
	Schema         string // key of a result schema in control
}

// declarations lists every role in default configuration order.
var declarations = []Declaration{
	{Name: RoleImplementer, Instructions: "implementer", Template: "implementer", Writes: true},
	{Name: RoleReviewer, Instructions: "reviewer", Template: "reviewer", Reviews: true, Judges: true},
	{Name: RoleDesignReviewer, Instructions: "reviewer", Template: "reviewer", Reviews: true, Judges: true},
	{Name: RoleRiskyReviewer, Instructions: "reviewer", Template: "reviewer", Reviews: true, Judges: true},
	{Name: RoleChecker, Instructions: "checker", Template: "checker", Judges: true},
	{Name: RolePlanner, Instructions: "planner", ReadsReferences: true, Schema: "planner"},
	{Name: RoleResolver, Instructions: "resolver", Writes: true, Mechanical: true, Schema: "resolver"},
	{Name: RoleFixer, Instructions: "fixer", Writes: true, Mechanical: true, Schema: "drafting"},
	{Name: RoleRechecker, Instructions: "rechecker", Judges: true, Schema: "rechecker"},
	{Name: RoleDesigner, Instructions: "designer", Writes: true, ReadsReferences: true, Schema: "drafting"},
	{Name: RoleRequirementJudge, Instructions: "requirement-judge", Template: "requirement-judge", Judges: true, FailuresExempt: true},
	{Name: RoleInvestigator, Instructions: "investigator", Writes: true, Schema: "investigator"},
	{Name: RoleTriager, Instructions: "triager", Judges: true, Schema: "triager"},
	{Name: RoleScout, Instructions: "scout", Judges: true, Schema: "scout"},
	{Name: RoleArchitecture, Instructions: "architecture", Judges: true, SpansFamilies: true, Schema: "architecture"},
	{Name: RoleDiagnoser, Instructions: "diagnoser", Optional: true, Judges: true, SpansFamilies: true, Schema: "diagnoser"},
	// A risk judge that cannot run leaves the change marked risky, so its
	// failures never stop the issue.
	{Name: RoleRiskJudge, Instructions: "risk-judge", Optional: true, Judges: true, FailuresExempt: true, Schema: "risk-judge"},
}

// Declared returns the role's declaration, or the zero value for an unknown role.
func Declared(name string) Declaration {
	for _, declaration := range declarations {
		if declaration.Name == name {
			return declaration
		}
	}
	return Declaration{}
}

// Declarations returns the role declarations in default configuration order.
func Declarations() []Declaration {
	return slices.Clone(declarations)
}

// roles lists every role. One that the file leaves out runs as the example
// configures it, unless it is optional.
var roles []string

// optionalRoles may be left out. Without the diagnoser an issue becomes Action
// needed undiagnosed, and without the risk judge only risk.paths and risk.label
// mark a head risky.
var optionalRoles []string

// templateOf names the template each templated role runs on.
var templateOf = map[string]string{}

func init() {
	for _, declaration := range declarations {
		roles = append(roles, declaration.Name)
		if declaration.Optional {
			optionalRoles = append(optionalRoles, declaration.Name)
		}
		if declaration.Template != "" {
			templateOf[declaration.Name] = declaration.Template
		}
	}
}
