// Package issue holds what kindling stores about one issue and what a job is
// given of what was observed of it: its document, the records and displays the
// document keeps, the Snapshot a job reads and the change it returns. Its
// functions say what is true of an issue. The attempts on the issue, and what
// their history says, belong to control/ledger. What should happen next, the
// limits and configuration that decides it, and every read or write outside
// memory belong to its callers.
//
// It may import only packages that import no part of the control loop, such as
// config, github, review and roles, and control/ledger. From config it takes
// role names and what a role is declared to do, never a loaded configuration.
package issue
