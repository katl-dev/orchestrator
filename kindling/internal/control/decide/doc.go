// Package decide is kindling's rule: it decides the one next step for an issue
// from the Facts read about it, the Rules in force and the Jobs a step is built
// from. It does no I/O and reads no clock or loop state, so the same input
// always gives the same Action.
//
// It leaves observing the facts, carrying the step out, ordering merges and
// counting capacity to its caller. It imports the values the facts are made of,
// the lane's view of an issue and the job packages, whose values it chooses but
// never runs. Neither package control nor anything that observes is imported
// here, and no job or lane package imports this one.
package decide
