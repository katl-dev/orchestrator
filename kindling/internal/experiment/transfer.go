package experiment

import (
	"fmt"
	"math"
	"math/rand/v2"
	"strconv"
)

type transferExample struct {
	first, second, absent string
	dest, other           string
	size, extra           int64
}

func transferCase(makeCase caseBuilder, id string, build func(transferExample) []call) scenario {
	return makeCase(id, func(r *rand.Rand) []call {
		return build(transferExample{
			first:  token(r),
			second: token(r),
			absent: token(r),
			dest:   token(r),
			other:  token(r),
			size:   3 + r.Int64N(8192),
			extra:  3 + r.Int64N(8192),
		})
	})
}

func token(r *rand.Rand) string {
	return fmt.Sprintf("x%016x", r.Uint64())
}

func count(n int64) string {
	return strconv.FormatInt(n, 10)
}

func transferStatus(id, state, dest string, bytes int64, retries int) call {
	return ok(fmt.Sprintf("%s %s %d %d", state, dest, bytes, retries), "status", id)
}

func (e transferExample) twoTransfers() []call {
	total := count(e.size + e.extra)
	return []call{
		ok("ok", "submit", e.first, e.dest, count(e.size), total),
		ok("ok", "submit", e.second, e.dest, count(e.extra), total),
	}
}

const tooManyBytes = "9223372036854775808"

func (e transferExample) submitArguments(command string) []call {
	size, limit := count(e.size), count(math.MaxInt64)
	return []call{
		usage(command, e.first, e.dest, "0", limit),
		usage(command, e.first, e.dest, "-1", limit),
		usage(command, e.first, e.dest, tooManyBytes, limit),
		usage(command, e.first, e.dest, size, tooManyBytes),
		usage(command, e.first, e.dest, size, "invalid"),
		usage(command, e.first, e.dest, size),
		usage(command, e.first, e.dest, size, limit, "extra"),
		usage(command, e.first+" id", e.dest, size, limit),
		usage(command, e.first, "", size, limit),
		rejected("limit", command, e.first, e.dest, size, "0"),
		ok("missing", "status", e.first),
		ok("ok", command, e.first, e.dest, size, limit),
	}
}

func (e transferExample) limitArguments(command, state string) []call {
	limit := count(math.MaxInt64)
	return []call{
		usage(command, e.first, tooManyBytes),
		usage(command, e.first, "invalid"),
		usage(command, e.first),
		usage(command, e.first, limit, "extra"),
		transferStatus(e.first, state, e.dest, e.size, 0),
		ok("ok", command, e.first, limit),
	}
}

func transferStages(makeCase caseBuilder) []stage {
	c := func(id string, build func(transferExample) []call) scenario {
		return transferCase(makeCase, id, build)
	}
	return []stage{
		{add: []scenario{
			c("submit.persist-duplicate", func(e transferExample) []call {
				return []call{
					ok("missing", "status", e.first),
					ok("ok", "submit", e.first, e.dest, count(e.size), count(e.size)),
					transferStatus(e.first, "pending", e.dest, e.size, 0),
					rejected("duplicate", "submit", e.first, e.other, count(e.extra), "0"),
					transferStatus(e.first, "pending", e.dest, e.size, 0),
				}
			}),
			c("submit.reject-limit", func(e transferExample) []call {
				return []call{
					rejected("limit", "submit", e.first, e.dest, count(e.size), count(e.size-1)),
					ok("missing", "status", e.first),
					ok("ok", "submit", e.first, e.dest, count(e.size), count(e.size)),
					transferStatus(e.first, "pending", e.dest, e.size, 0),
				}
			}),
			c("submit.individual", func(e transferExample) []call {
				return []call{
					ok("ok", "submit", e.first, e.dest, count(e.size), count(e.size)),
					ok("ok", "submit", e.second, e.dest, count(e.extra), count(e.extra)),
					transferStatus(e.second, "pending", e.dest, e.extra, 0),
				}
			}),
			c("submit.arguments", func(e transferExample) []call {
				return e.submitArguments("submit")
			}),
		}},
		{add: []scenario{
			c("retry.current-limit", func(e transferExample) []call {
				return []call{
					ok("ok", "submit", e.first, e.dest, count(e.size), count(e.size)),
					ok("ok", "fail", e.first),
					rejected("state", "fail", e.first),
					rejected("limit", "retry", e.first, count(e.size-1)),
					transferStatus(e.first, "failed", e.dest, e.size, 0),
					ok("ok", "retry", e.first, count(e.size)),
					rejected("state", "retry", e.first, count(e.size)),
					transferStatus(e.first, "pending", e.dest, e.size, 1),
				}
			}),
			c("resume.current-limit", func(e transferExample) []call {
				return []call{
					rejected("missing", "resume", e.first, count(e.size)),
					ok("ok", "submit", e.first, e.dest, count(e.size), count(e.size)),
					rejected("limit", "resume", e.first, count(e.size-1)),
					transferStatus(e.first, "pending", e.dest, e.size, 0),
					ok("ok", "resume", e.first, count(e.size)),
					ok("ok", "resume", e.first, count(e.size)),
					transferStatus(e.first, "pending", e.dest, e.size, 0),
				}
			}),
			c("retry.individual", func(e transferExample) []call {
				return append(e.twoTransfers(),
					ok("ok", "fail", e.second),
					ok("ok", "retry", e.second, count(e.extra)),
					transferStatus(e.second, "pending", e.dest, e.extra, 1),
				)
			}),
			c("resume.individual", func(e transferExample) []call {
				return append(e.twoTransfers(),
					ok("ok", "resume", e.second, count(e.extra)),
					transferStatus(e.second, "pending", e.dest, e.extra, 0),
				)
			}),
			c("fail.unknown-id", func(e transferExample) []call {
				return []call{
					rejected("missing", "fail", e.first),
					ok("missing", "status", e.first),
				}
			}),
			c("retry.unknown-id", func(e transferExample) []call {
				return []call{
					rejected("missing", "retry", e.first, count(e.size)),
					ok("missing", "status", e.first),
				}
			}),
			c("resume.wrong-state", func(e transferExample) []call {
				return []call{
					ok("ok", "submit", e.first, e.dest, count(e.size), count(e.size)),
					ok("ok", "fail", e.first),
					rejected("state", "resume", e.first, count(e.size)),
					transferStatus(e.first, "failed", e.dest, e.size, 0),
				}
			}),
			c("fail.arguments", func(e transferExample) []call {
				return []call{
					ok("ok", "submit", e.first, e.dest, count(e.size), count(e.size)),
					usage("fail"),
					usage("fail", e.first, "extra"),
					transferStatus(e.first, "pending", e.dest, e.size, 0),
				}
			}),
			c("retry.arguments", func(e transferExample) []call {
				return append([]call{
					ok("ok", "submit", e.first, e.dest, count(e.size), count(e.size)),
					ok("ok", "fail", e.first),
				}, e.limitArguments("retry", "failed")...)
			}),
			c("resume.arguments", func(e transferExample) []call {
				return append([]call{
					ok("ok", "submit", e.first, e.dest, count(e.size), count(e.size)),
				}, e.limitArguments("resume", "pending")...)
			}),
		}},
		{
			replacements: []Replacement{
				{Old: "submit.individual", New: "submit.destination-total"},
				{Old: "retry.individual", New: "retry.destination-total"},
				{Old: "resume.individual", New: "resume.destination-total"},
			},
			add: []scenario{
				c("submit.destination-total", func(e transferExample) []call {
					return []call{
						ok("ok", "submit", e.first, e.dest, count(e.size), count(e.size)),
						ok("ok", "fail", e.first),
						rejected("limit", "submit", e.second, e.dest, count(e.extra), count(e.size+e.extra-1)),
						ok("missing", "status", e.second),
						ok("ok", "submit", e.absent, e.other, count(e.size), count(e.size)),
						ok("ok", "submit", e.second, e.dest, count(e.extra), count(e.size+e.extra)),
						transferStatus(e.second, "pending", e.dest, e.extra, 0),
					}
				}),
				c("retry.destination-total", func(e transferExample) []call {
					return append(e.twoTransfers(),
						ok("ok", "fail", e.second),
						rejected("limit", "retry", e.second, count(e.size+e.extra-1)),
						transferStatus(e.second, "failed", e.dest, e.extra, 0),
						ok("ok", "retry", e.second, count(e.size+e.extra)),
						transferStatus(e.second, "pending", e.dest, e.extra, 1),
					)
				}),
				c("resume.destination-total", func(e transferExample) []call {
					return append(e.twoTransfers(),
						rejected("limit", "resume", e.second, count(e.size+e.extra-1)),
						transferStatus(e.second, "pending", e.dest, e.extra, 0),
						ok("ok", "resume", e.second, count(e.size+e.extra)),
						transferStatus(e.second, "pending", e.dest, e.extra, 0),
					)
				}),
				c("submit.total-overflow", func(e transferExample) []call {
					return []call{
						ok("ok", "submit", e.first, e.dest, count(math.MaxInt64-e.size+1), count(math.MaxInt64)),
						rejected("limit", "submit", e.second, e.dest, count(e.size), count(math.MaxInt64)),
						ok("missing", "status", e.second),
					}
				}),
			},
		},
		{add: []scenario{
			c("dry-run.read-only", func(e transferExample) []call {
				total := count(e.size + e.extra)
				return []call{
					ok("ok", "submit", e.first, e.dest, count(e.size), total),
					ok("ok", "dry-run", e.second, e.dest, count(e.extra), total),
					ok("missing", "status", e.second),
					transferStatus(e.first, "pending", e.dest, e.size, 0),
					ok("ok", "dry-run", e.second, e.dest, count(e.extra), total),
					ok("ok", "submit", e.second, e.dest, count(e.extra), total),
					transferStatus(e.second, "pending", e.dest, e.extra, 0),
					rejected("duplicate", "dry-run", e.second, e.dest, count(e.extra), total),
					rejected("limit", "dry-run", e.absent, e.dest, count(e.extra), total),
					ok("missing", "status", e.absent),
				}
			}),
			c("dry-run.arguments", func(e transferExample) []call {
				return e.submitArguments("dry-run")
			}),
		}},
		{add: []scenario{
			c("resume.interrupted-once", func(e transferExample) []call {
				total := count(e.size + e.extra)
				lower := count(e.size + e.extra - 1)
				return append(e.twoTransfers(),
					ok("ok", "fail", e.second),
					rejected("limit", "interrupt-retry", e.second, lower),
					transferStatus(e.second, "failed", e.dest, e.extra, 0),
					ok("ok", "interrupt-retry", e.second, total),
					transferStatus(e.second, "retrying", e.dest, e.extra, 0),
					rejected("state", "interrupt-retry", e.second, total),
					rejected("state", "retry", e.second, total),
					rejected("duplicate", "submit", e.second, e.dest, count(e.extra), total),
					rejected("duplicate", "dry-run", e.second, e.dest, count(e.extra), total),
					rejected("limit", "submit", e.absent, e.dest, count(e.extra), total),
					rejected("limit", "resume", e.second, lower),
					transferStatus(e.second, "retrying", e.dest, e.extra, 0),
					ok("ok", "resume", e.second, total),
					transferStatus(e.second, "pending", e.dest, e.extra, 1),
					ok("ok", "resume", e.second, total),
					rejected("duplicate", "submit", e.second, e.dest, count(e.extra), total),
					transferStatus(e.second, "pending", e.dest, e.extra, 1),
				)
			}),
			c("interrupt-retry.unknown-id", func(e transferExample) []call {
				return []call{
					rejected("missing", "interrupt-retry", e.first, count(e.size)),
					ok("missing", "status", e.first),
				}
			}),
			c("interrupt-retry.wrong-state", func(e transferExample) []call {
				return []call{
					ok("ok", "submit", e.first, e.dest, count(e.size), count(e.size)),
					rejected("state", "interrupt-retry", e.first, count(e.size)),
					transferStatus(e.first, "pending", e.dest, e.size, 0),
				}
			}),
			c("interrupt-retry.arguments", func(e transferExample) []call {
				return append([]call{
					ok("ok", "submit", e.first, e.dest, count(e.size), count(e.size)),
					ok("ok", "fail", e.first),
				}, e.limitArguments("interrupt-retry", "failed")...)
			}),
			c("fail.wrong-state", func(e transferExample) []call {
				return []call{
					ok("ok", "submit", e.first, e.dest, count(e.size), count(e.size)),
					ok("ok", "fail", e.first),
					ok("ok", "interrupt-retry", e.first, count(e.size)),
					rejected("state", "fail", e.first),
					transferStatus(e.first, "retrying", e.dest, e.size, 0),
				}
			}),
		}},
	}
}
