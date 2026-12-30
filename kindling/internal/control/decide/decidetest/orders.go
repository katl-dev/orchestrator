package decidetest

import (
	"reflect"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/fix"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/implement"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/scout"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/triage"
)

// OrderOf is the order of type T that the decided job was built with, else nil.
func OrderOf[T any](job jobs.Job) *T {
	v := reflect.ValueOf(job)
	if v.Kind() != reflect.Struct {
		return nil
	}
	if f := v.FieldByName("Order"); f.IsValid() {
		if o, ok := f.Interface().(T); ok {
			return &o
		}
	}
	return nil
}

// FixOf is what the decided implement or fix step answers, else nil.
func FixOf(job jobs.Job) *issue.Fix {
	if o := OrderOf[implement.Order](job); o != nil {
		return o.Fix
	}
	if o := OrderOf[fix.Order](job); o != nil {
		return &o.Fix
	}
	return nil
}

// TriageOf is the order of a decided triage, else the zero order.
func TriageOf(job jobs.Job) triage.Order {
	if o := OrderOf[triage.Order](job); o != nil {
		return *o
	}
	return triage.Order{}
}

// ScoutOf is the order of a decided scout, else nil.
func ScoutOf(job jobs.Job) *scout.Order { return OrderOf[scout.Order](job) }
