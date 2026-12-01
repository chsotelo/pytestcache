package main

import (
	"fmt"
	"time"

	"github.com/chsotelo/pytestcache/internal/config"
	"github.com/chsotelo/pytestcache/internal/runlog"
)

// runFinish is everything known when a logged run ends.
type runFinish struct {
	inv         runInvocation
	trace       *runlog.Trace
	started     time.Time
	code        int
	err         error
	interrupted bool
}

// finishRunLog completes the record and appends it to the run log.
// Nothing here may change the outcome of the test run: failures are reported and dropped.
func finishRunLog(fin runFinish) {
	stderr := fin.inv.stderr
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(stderr, "ptc: warning: run log failed: %v\n", r)
		}
	}()
	baseDir, err := config.CacheBaseDir()
	if err != nil {
		return
	}
	log := runlog.OpenLog(baseDir)
	rec := completeRecord(fin)
	if history, err := log.ReadRepoHistory(rec.RepoID); err == nil {
		rec.Anomalies = append(rec.Anomalies, runlog.DetectAnomalies(rec, history)...)
	}
	line, err := runlog.EncodeLine(rec)
	if err == nil {
		err = log.AppendLine(line)
	}
	if err != nil {
		fmt.Fprintf(stderr, "ptc: warning: %v\n", err)
	}
}

func completeRecord(fin runFinish) runlog.Record {
	trace := fin.trace
	switch {
	case fin.interrupted:
		trace.AddAnomaly(runlog.AnomalyInterrupted, "stopped by a signal")
	case fin.err != nil:
		trace.AddAnomaly(runlog.AnomalyInternalError, fin.err.Error())
	}
	rec := trace.CopyRecord()
	rec.DurationMs = time.Since(fin.started).Milliseconds()
	rec.PTCExit = fin.code
	if fin.err != nil && !fin.interrupted {
		rec.Error = fin.err.Error()
	}
	return rec
}
