package store

import (
	"github.com/MichaelKinsy/PiG/chord/next/data"
	"github.com/MichaelKinsy/PiG/chord/sqlite"
)

// Ports packages/chord/src/store/cache-check.ts (ERNDL-1354, design §6 and §10 "Cached tables"):
// synchronous step checks running in the commit step's `check` phase before writes.

// Viewable is implemented by *TableCache and host reference cached handles to open a step-scoped view.
type Viewable interface {
	ViewAt(transaction sqlite.SqliteExecutor, scope *CheckScope) (any, error)
}

// CheckRead opens a step-scoped view of a TableCache or cached-member handle during tx.Check.
type CheckRead struct {
	executor sqlite.SqliteExecutor
	scope    *CheckScope
}

// Cache returns a CacheView of a single Viewable cache (TableCache or single ReferenceCache).
func (r CheckRead) Cache(target Viewable) (*CacheView, error) {
	if !r.scope.Open {
		return nil, data.Invalid(data.ReasonArgs, "a step check's read used after its check")
	}
	if target == nil {
		return nil, data.Invalid(data.ReasonArgs, "a step check's read expects a cache")
	}
	v, err := target.ViewAt(r.executor, r.scope)
	if err != nil {
		return nil, err
	}
	cv, ok := v.(*CacheView)
	if !ok {
		return nil, data.Invalid(data.ReasonArgs, "a step check's Cache read expects a single cache")
	}
	return cv, nil
}

// Facts returns a map of named CacheViews for a Viewable cached member handle (ReferenceCached).
func (r CheckRead) Facts(target Viewable) (map[string]*CacheView, error) {
	if !r.scope.Open {
		return nil, data.Invalid(data.ReasonArgs, "a step check's read used after its check")
	}
	if target == nil {
		return nil, data.Invalid(data.ReasonArgs, "a step check's read expects a cached member")
	}
	v, err := target.ViewAt(r.executor, r.scope)
	if err != nil {
		return nil, err
	}
	m, ok := v.(map[string]*CacheView)
	if !ok {
		return nil, data.Invalid(data.ReasonArgs, "a step check's Facts read expects a cached member")
	}
	return m, nil
}

// CheckFunc is a synchronous step check function passed to tx.Check.
type CheckFunc func(read CheckRead) error

type stagedCheck struct {
	check   CheckFunc
	refused func(error)
}

func (s *stagedCheck) StageOrder() WriteOrder { return OrderCheck }

func (s *stagedCheck) Apply(step *Step) ([]StoreWrite, error) {
	scope := &CheckScope{Open: true}
	defer func() { scope.Open = false }()
	if err := s.check(CheckRead{executor: step.Executor, scope: scope}); err != nil {
		if s.refused != nil {
			s.refused(err)
		}
		return nil, err
	}
	return nil, nil
}

// StageCheck stages a synchronous step check in the commit's first ("check") phase.
func StageCheck(check CheckFunc, refused func(error)) StagedWrite {
	return &stagedCheck{check: check, refused: refused}
}
