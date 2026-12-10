package main

// fillstore.go — the latest fill each plan verb was offered, kept for the next attempt (RUN-050 F6). A
// retry runs in a fresh worktree, so the gitignored .aiarch/fill/<planKey>.json the stp wrote is gone
// and it refills the whole form (~190 holes on RUN-050). checkTestPlan, recordPhaseArtifact and
// reportPlanBlocker each keep the fill they gate in the venue's fill store (AIARCH_FILL_STORE): one file
// per plan key, the latest offer replacing the last, dropped once the plan records. The local venue
// keeps one store per activity branch outside every worktree and outside git, and seeds the next
// attempt's .aiarch/fill/ from it. Keeping is best effort: the store is a cost saving, never a gate, so
// a write it cannot make never fails the verb.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// keepFill keeps fill as the latest one offered for the plan of key, when the session has a store.
func (s *Session) keepFill(key string, fill json.RawMessage) {
	path, ok := s.fillStorePath(key)
	if !ok {
		return
	}
	if err := os.MkdirAll(s.FillStore, 0o750); err != nil {
		return
	}
	tmp, err := os.CreateTemp(s.FillStore, ".keep-*")
	if err != nil {
		return
	}
	_, werr := tmp.Write(fill)
	cerr := tmp.Close()
	if werr != nil || cerr != nil || os.Rename(tmp.Name(), path) != nil {
		_ = os.Remove(tmp.Name()) // best effort, see the file comment
	}
}

// dropFill forgets the fill kept for the plan of key: the plan is recorded, so no attempt needs it.
func (s *Session) dropFill(key string) {
	if path, ok := s.fillStorePath(key); ok {
		_ = os.Remove(path) // best effort, see the file comment
	}
}

// fillStorePath is the store's file for the plan of key: <store>/<key>.json, the name the stp writes
// it under in .aiarch/fill/. ok is false without a store or for a key that is not one plain file name.
func (s *Session) fillStorePath(key string) (string, bool) {
	key = strings.TrimSpace(key)
	if s.FillStore == "" || key == "" || strings.HasPrefix(key, ".") || strings.ContainsAny(key, `/\`) || filepath.Base(key) != key {
		return "", false
	}
	return filepath.Join(s.FillStore, key+".json"), true
}
