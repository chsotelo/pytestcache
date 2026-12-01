package pytest

import (
	"github.com/chsotelo/pytestcache/internal/cache"
)

// lookupDuration is the last duration scheduling uses. The index answers
// when it has a meta record; any doubt reads the meta JSON.
func lookupDuration(env *runEnv, st *targetState) (int64, bool) {
	if env == nil || st == nil {
		return 0, false
	}
	if env.lookupIdx != nil {
		if base, ok := env.lookupIdx.LookupBase(st.baseKey); ok && base.HasMeta {
			return base.Meta.LastDurationMs, true
		}
	}
	rel := relSlashPath(env.proj.RepoRoot, st.absPath)
	meta := env.store.LoadTestMeta(rel)
	if meta == nil {
		return 0, false
	}
	return meta.LastDurationMs, true
}

// noteQuarantineIndex records a quarantine flag for the single index write
// at the end of the run. It does not take the index lock and does not
// rewrite the file: a run that quarantines many files still writes once.
func (e *runEnv) noteQuarantineIndex(testFile string, quarantined bool) {
	if e == nil || testFile == "" {
		return
	}
	e.indexMu.Lock()
	defer e.indexMu.Unlock()
	if e.indexQuarantine == nil {
		e.indexQuarantine = map[string]bool{}
	}
	e.indexQuarantine[testFile] = quarantined
	e.indexDirty = true
}

// finishLookupIndex writes the index once. Persist and quarantine only
// accumulate records in memory; this is the one lock, the one re-read, and
// the one fsync+rename of the run. A missing or doubted index is rebuilt
// from JSON inside that same write, so a concurrent run's records survive
// and this run's writes replace the bases it owns.
func (e *runEnv) finishLookupIndex() {
	if e == nil || e.store == nil {
		return
	}
	pending, quarantine, dirty := e.takeIndexAccum()
	if !dirty && !e.indexNeedsRebuild() {
		return
	}
	err := e.store.UpdateLookupIndex(func(idx *cache.LookupIndex) error {
		if e.indexNeedsRebuild() {
			rebuilt, err := e.store.RebuildLookupIndexInMemory()
			if err != nil {
				return err
			}
			*idx = *rebuilt
		} else {
			for baseKey, rec := range pending {
				applyPendingBase(idx, baseKey, rec)
			}
		}
		// Quarantine is applied after the rebuild. A rebuild reads the JSON
		// quarantine file, which a verify/revalidate run already updated, and
		// the queued flags cover a write that landed in the same command.
		for testFile, quarantined := range quarantine {
			idx.SetQuarantined(testFile, quarantined)
		}
		return nil
	})
	if err != nil {
		e.noteIndexMiss()
		e.store.InvalidateLookupIndex()
	}
}

// queueIndexUpdate keeps one base's index record in memory. The file is not
// touched. A later call for the same baseKey replaces the record: persist
// writes a base once, and the last write is the one the index must name.
func (e *runEnv) queueIndexUpdate(baseKey string, rec cache.IndexPendingBase) {
	if e == nil || baseKey == "" {
		return
	}
	e.indexMu.Lock()
	defer e.indexMu.Unlock()
	if e.indexPending == nil {
		e.indexPending = map[string]cache.IndexPendingBase{}
	}
	e.indexPending[baseKey] = rec
	e.indexDirty = true
}

func (e *runEnv) takeIndexAccum() (map[string]cache.IndexPendingBase, map[string]bool, bool) {
	if e == nil {
		return nil, nil, false
	}
	e.indexMu.Lock()
	defer e.indexMu.Unlock()
	pending := e.indexPending
	quarantine := e.indexQuarantine
	dirty := e.indexDirty
	e.indexPending = nil
	e.indexQuarantine = nil
	e.indexDirty = false
	return pending, quarantine, dirty
}

// queueIndexMeta updates the duration of a base this run already queued.
// A failed or uncacheable file has no new entry; its previous fullKeys
// stay. A base this run did not otherwise touch is not invented here: the
// end-of-run rebuild, triggered when the index was missing, covers it.
func (e *runEnv) queueIndexMeta(baseKey, testFile string, meta *cache.TestFileMeta) {
	if e == nil || baseKey == "" {
		return
	}
	e.indexMu.Lock()
	defer e.indexMu.Unlock()
	pending, ok := e.indexPending[baseKey]
	if !ok {
		return
	}
	pending.Meta = meta
	if testFile != "" {
		pending.TestFile = testFile
	}
	e.indexPending[baseKey] = pending
}

func applyPendingBase(idx *cache.LookupIndex, baseKey string, rec cache.IndexPendingBase) {
	if rec.Drop {
		idx.DropBase(baseKey)
		return
	}
	idx.PutBase(baseKey, rec.TestFile, rec.Variants, rec.FullKeys, rec.Meta, rec.Quarantined)
}
