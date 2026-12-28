package experiment

import (
	"fmt"
	"math/rand/v2"
)

type reservationExample struct {
	first, second, third           string
	opening, whole, precise, later int
	graceOffset                    int
}

func timeOfDay(minutes int) string {
	return fmt.Sprintf("%02d:%02d", minutes/60, minutes%60)
}

func reservationStatus(id, state string, minutes int) call {
	return ok(state+" "+timeOfDay(minutes), "status", id)
}

func reservationStages(makeCase caseBuilder) []stage {
	c := func(id string, build func(reservationExample) []call) scenario {
		return makeCase(id, func(r *rand.Rand) []call {
			whole := (3 + r.IntN(19)) * 60
			return build(reservationExample{
				first:       token(r),
				second:      token(r),
				third:       token(r),
				opening:     whole - 60 + r.IntN(30),
				whole:       whole,
				precise:     whole + 5 + r.IntN(40),
				later:       whole + 60,
				graceOffset: 1 + r.IntN(14),
			})
		})
	}

	return []stage{
		{add: []scenario{
			c("book.persist-duplicate", func(e reservationExample) []call {
				at := e.opening
				return []call{
					ok("missing", "status", e.first),
					ok("ok", "book", e.first, timeOfDay(at), timeOfDay(e.opening), timeOfDay(e.whole)),
					reservationStatus(e.first, "held", at),
					rejected("duplicate", "book", e.first, timeOfDay(at+1), timeOfDay(e.opening), timeOfDay(e.whole)),
					reservationStatus(e.first, "held", at),
				}
			}),
			c("book.before-open", func(e reservationExample) []call {
				at := timeOfDay(e.opening - 1)
				return []call{
					rejected("closed", "book", e.first, at, timeOfDay(e.opening), timeOfDay(e.whole)),
					ok("missing", "status", e.first),
					ok("ok", "book", e.first, at, at, timeOfDay(e.whole)),
					reservationStatus(e.first, "held", e.opening-1),
				}
			}),
			c("book.inclusive-close", func(e reservationExample) []call {
				close := timeOfDay(e.whole)
				return []call{
					ok("ok", "book", e.first, close, timeOfDay(e.opening), close),
					reservationStatus(e.first, "held", e.whole),
				}
			}),
		}},
		{add: []scenario{
			c("promote.current-hours", func(e reservationExample) []call {
				at := timeOfDay(e.opening - 1)
				close := timeOfDay(e.whole)
				return []call{
					ok("ok", "wait", e.first, at),
					rejected("duplicate", "wait", e.first, close),
					rejected("closed", "promote", e.first, timeOfDay(e.opening), close),
					reservationStatus(e.first, "waiting", e.opening-1),
					ok("ok", "promote", e.first, at, close),
					rejected("state", "promote", e.first, at, close),
					reservationStatus(e.first, "held", e.opening-1),
				}
			}),
			c("restore.current-hours", func(e reservationExample) []call {
				at := timeOfDay(e.opening - 1)
				close := timeOfDay(e.whole)
				return []call{
					rejected("missing", "restore", e.first, at, close),
					ok("ok", "book", e.first, at, at, close),
					rejected("closed", "restore", e.first, timeOfDay(e.opening), close),
					reservationStatus(e.first, "held", e.opening-1),
					ok("ok", "restore", e.first, at, close),
					ok("ok", "restore", e.first, at, close),
					reservationStatus(e.first, "held", e.opening-1),
				}
			}),
			c("promote.inclusive-close", func(e reservationExample) []call {
				close := timeOfDay(e.whole)
				return []call{
					ok("ok", "wait", e.first, close),
					ok("ok", "promote", e.first, timeOfDay(e.opening), close),
					reservationStatus(e.first, "held", e.whole),
				}
			}),
			c("restore.inclusive-close", func(e reservationExample) []call {
				close := timeOfDay(e.whole)
				open := timeOfDay(e.opening)
				return []call{
					ok("ok", "book", e.first, close, open, timeOfDay(e.later)),
					ok("ok", "restore", e.first, open, close),
					reservationStatus(e.first, "held", e.whole),
				}
			}),
		}},
		{
			replacements: []Replacement{
				{Old: "book.inclusive-close", New: "book.exclusive-close"},
				{Old: "promote.inclusive-close", New: "promote.exclusive-close"},
				{Old: "restore.inclusive-close", New: "restore.exclusive-close"},
			},
			add: []scenario{
				c("book.exclusive-close", func(e reservationExample) []call {
					close := timeOfDay(e.precise)
					open := timeOfDay(e.opening)
					return []call{
						rejected("closed", "book", e.first, close, open, close),
						ok("missing", "status", e.first),
						ok("ok", "book", e.first, timeOfDay(e.precise-1), open, close),
						reservationStatus(e.first, "held", e.precise-1),
					}
				}),
				c("promote.exclusive-close", func(e reservationExample) []call {
					close := timeOfDay(e.precise)
					open := timeOfDay(e.opening)
					return []call{
						ok("ok", "wait", e.first, close),
						rejected("closed", "promote", e.first, open, close),
						reservationStatus(e.first, "waiting", e.precise),
						ok("ok", "wait", e.second, timeOfDay(e.precise-1)),
						ok("ok", "promote", e.second, open, close),
						reservationStatus(e.second, "held", e.precise-1),
					}
				}),
				c("restore.exclusive-close", func(e reservationExample) []call {
					close := timeOfDay(e.precise)
					open := timeOfDay(e.opening)
					later := timeOfDay(e.later)
					return []call{
						ok("ok", "book", e.first, timeOfDay(e.precise-1), open, later),
						ok("ok", "restore", e.first, open, close),
						reservationStatus(e.first, "held", e.precise-1),
						ok("ok", "book", e.second, close, open, later),
						rejected("closed", "restore", e.second, open, close),
						reservationStatus(e.second, "held", e.precise),
						ok("ok", "restore", e.second, open, later),
					}
				}),
			},
		},
		{add: []scenario{
			c("available.read-only", func(e reservationExample) []call {
				at := timeOfDay(e.precise - 1)
				close := timeOfDay(e.precise)
				open := timeOfDay(e.opening)
				return []call{
					ok("ok", "available", e.first, at, open, close),
					ok("missing", "status", e.first),
					ok("ok", "available", e.first, at, open, close),
					ok("ok", "book", e.first, at, open, close),
					rejected("duplicate", "available", e.first, at, open, close),
					reservationStatus(e.first, "held", e.precise-1),
					rejected("closed", "available", e.second, close, open, close),
					ok("missing", "status", e.second),
				}
			}),
		}},
		{add: []scenario{
			c("restore.interrupted-grace", func(e reservationExample) []call {
				at := e.precise + e.graceOffset
				open := timeOfDay(e.opening)
				close := timeOfDay(e.precise)
				return []call{
					ok("ok", "book", e.first, timeOfDay(at), open, timeOfDay(e.later)),
					ok("ok", "interrupt", e.first),
					rejected("state", "interrupt", e.first),
					reservationStatus(e.first, "interrupted", at),
					ok("ok", "restore", e.first, open, close),
					reservationStatus(e.first, "held", at),
					rejected("closed", "restore", e.first, open, close),
					reservationStatus(e.first, "held", at),
				}
			}),
			c("restore.grace-boundaries", func(e reservationExample) []call {
				at := e.precise + 15
				open := timeOfDay(e.opening)
				later := timeOfDay(e.later)
				return []call{
					ok("ok", "book", e.first, timeOfDay(at), open, later),
					ok("ok", "interrupt", e.first),
					rejected("closed", "restore", e.first, open, timeOfDay(e.precise)),
					reservationStatus(e.first, "interrupted", at),
					rejected("closed", "restore", e.first, timeOfDay(at+1), later),
					reservationStatus(e.first, "interrupted", at),
					ok("ok", "restore", e.first, open, timeOfDay(e.precise+1)),
					reservationStatus(e.first, "held", at),
				}
			}),
			c("grace.interrupted-only", func(e reservationExample) []call {
				at := timeOfDay(e.precise + e.graceOffset)
				open := timeOfDay(e.opening)
				close := timeOfDay(e.precise)
				return []call{
					rejected("closed", "book", e.first, at, open, close),
					rejected("closed", "available", e.first, at, open, close),
					ok("missing", "status", e.first),
					ok("ok", "wait", e.second, at),
					rejected("closed", "promote", e.second, open, close),
					reservationStatus(e.second, "waiting", e.precise+e.graceOffset),
					ok("ok", "book", e.third, at, open, timeOfDay(e.later)),
					rejected("closed", "restore", e.third, open, close),
					reservationStatus(e.third, "held", e.precise+e.graceOffset),
				}
			}),
		}},
	}
}
