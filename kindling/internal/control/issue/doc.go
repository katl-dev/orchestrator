// Package issue holds what kindling stores about one issue and what a job is
// given of what was observed of it: its document, the ledger of attempts with
// the queries over it, the records the document keeps, the Snapshot a job reads
// and the change it returns. Its functions say what is true of an
// issue. What should happen next, the limits and configuration that decides it,
// and every read or write outside memory belong to its callers.
//
// It may import only packages that import no part of the control loop, such as
// config, github, review and roles. From config it takes role names and what a
// role is declared to do, never a loaded configuration.
package issue
