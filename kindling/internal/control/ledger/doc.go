// Package ledger holds what kindling records of the attempts on one issue: what
// an attempt records, how attempts are classed and counted, and the questions
// the rules ask of that history. It takes no limits or configuration; what a
// count permits and what happens next belong to its callers.
//
// It may import only packages that import no part of the control loop, such as
// config, github and roles, and never control/issue, which holds the issue's
// document. From config it takes role names and what a role is declared to do,
// never a loaded configuration.
package ledger
