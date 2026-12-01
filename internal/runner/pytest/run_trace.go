package pytest

import (
	"fmt"

	"github.com/chsotelo/pytestcache/internal/runlog"
)

// traceCounts is what a run knows about its files once the plan is settled.
type traceCounts struct {
	discovered  int
	cached      int
	run         int
	notAffected int
	misses      []*targetState
}

// attachTrace connects the run log trace to this run.
func (e *runEnv) attachTrace(trace *runlog.Trace) {
	e.trace = trace
	if trace == nil {
		return
	}
	trace.SetRepo(e.proj.RepoRoot, e.store.RepoID)
	repoDir := e.store.RepoDir
	e.store.OnCorrupt = func(path string) {
		trace.AddAnomaly(runlog.AnomalyInternalError, "corrupt cache file removed: "+relSlashPath(repoDir, path))
	}
}

// traceFileCounts records the file counts and flags files that ran because they are quarantined.
func (e *runEnv) traceFileCounts(counts traceCounts) {
	quarantined, revalidated, example := 0, 0, ""
	for _, st := range counts.misses {
		if st.revalidating {
			revalidated++
		}
		relRepo := relSlashPath(e.proj.RepoRoot, st.absPath)
		if _, held := e.quarantine.lookupEntry(relRepo); held {
			quarantined++
			if example == "" {
				example = relRepo
			}
		}
	}
	e.trace.SetFiles(runlog.FileCounts{
		Discovered:  counts.discovered,
		Cached:      counts.cached,
		Run:         counts.run,
		Quarantined: quarantined,
		Revalidated: revalidated,
	})
	if quarantined > 0 {
		e.trace.AddAnomaly(runlog.AnomalyQuarantined,
			fmt.Sprintf("%d quarantined file(s) ran uncached, e.g. %s", quarantined, example))
	}
}
