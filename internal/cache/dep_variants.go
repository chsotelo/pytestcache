package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// DepVariant is one observed set of inputs of a test file.
type DepVariant struct {
	Deps              []string          `json:"deps"`
	EnvVars           []string          `json:"envVars,omitempty"`
	ExecutedFuncs     []ExecutedFunc    `json:"executedFuncs,omitempty"`
	Skeleton          map[string]string `json:"skeleton,omitempty"`
	Bodies            map[string]string `json:"bodies,omitempty"`
	StaticOnly        bool              `json:"staticOnly,omitempty"`
	ProbeMode         bool              `json:"probeMode,omitempty"`
	InstrumentedFiles []string          `json:"instrumentedFiles,omitempty"`
	WholeFileDeps     []string          `json:"wholeFileDeps,omitempty"`
}

const maxOlderDepVariants = 7

// Variants returns every known dependency list, the newest first.
func (r *DepRecord) Variants() []DepVariant {
	out := make([]DepVariant, 0, len(r.Older)+1)
	out = append(out, r.primaryVariant())
	return append(out, r.Older...)
}

func (r *DepRecord) primaryVariant() DepVariant {
	return DepVariant{
		Deps:              r.Deps,
		EnvVars:           r.EnvVars,
		ExecutedFuncs:     r.ExecutedFuncs,
		Skeleton:          r.Skeleton,
		Bodies:            r.Bodies,
		StaticOnly:        r.StaticOnly,
		ProbeMode:         r.ProbeMode,
		InstrumentedFiles: r.InstrumentedFiles,
		WholeFileDeps:     r.WholeFileDeps,
	}
}

func variantSignature(v DepVariant) string {
	data, _ := json.Marshal(v)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func keepOlderVariants(previous *DepRecord, next DepRecord) []DepVariant {
	if previous == nil {
		return nil
	}
	seen := map[string]struct{}{variantSignature(next.primaryVariant()): {}}
	var kept []DepVariant
	for _, v := range previous.Variants() {
		sig := variantSignature(v)
		if _, dup := seen[sig]; dup || len(kept) >= maxOlderDepVariants {
			continue
		}
		seen[sig] = struct{}{}
		kept = append(kept, v)
	}
	return kept
}
