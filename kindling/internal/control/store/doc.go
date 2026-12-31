// Package store holds kindling's durable state: the SQLite file, its schema and
// the steps that import and upgrade it, the state lock, the per-issue locks and
// transactions, and the rule that a document and the rows kept beside it change
// together or not at all. It also keeps the filing registrations and serializes
// planning-trial enrollment with issue decisions. What is true of an issue
// belongs to issue. What should happen next, the limits that decide it and the
// type of the repository's review document belong to its callers, which pass
// an edit for the store to apply atomically. An edit does no I/O and takes no
// other lock.
//
// It may import issue and packages outside the control loop, never control.
package store
