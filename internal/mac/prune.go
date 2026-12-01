package mac

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

// PruneOptions control eviction. Zero values mean defaults.
type PruneOptions struct {
	DryRun    bool     `json:"dry_run,omitempty"`
	MaxAge    int      `json:"max_age_days,omitempty"` // evict idle workspaces older than this (default 14)
	MinFreeGB int      `json:"min_free_gb,omitempty"`  // then evict LRU until this much is free (default 50)
	Evict     []string `json:"evict,omitempty"`        // workspace keys whose Linux worktree is gone
}

type PruneAction struct {
	Kind   string `json:"kind"` // workspace, repo, job, binary, queue, gc
	Target string `json:"target"`
	Reason string `json:"reason"`
}

type PruneResult struct {
	DryRun      bool          `json:"dry_run"`
	Actions     []PruneAction `json:"actions"`
	Kept        []string      `json:"kept_locked,omitempty"`
	FreeGBStart float64       `json:"free_gb_before"`
	FreeGBEnd   float64       `json:"free_gb_after"`
}

// WorkspaceInfo is what `outboard prune` on Linux uses to find workspaces
// whose worktree no longer exists.
type WorkspaceInfo struct {
	Key      string    `json:"key"`
	ClientID string    `json:"client_id"`
	Path     string    `json:"path"`
	RepoID   string    `json:"repo_id,omitempty"`
	LastUsed time.Time `json:"last_used"`
	Locked   bool      `json:"locked"`
}

func (r Root) Workspaces(clientID string) []WorkspaceInfo {
	metas, _ := filepath.Glob(r.Path("ws", "*", "*", "meta.json"))
	var out []WorkspaceInfo
	for _, mp := range metas {
		dir := filepath.Dir(mp)
		ws := Workspace{Root: r, Dir: dir, Key: filepath.Base(dir), ClientID: filepath.Base(filepath.Dir(dir))}
		if clientID != "" && ws.ClientID != clientID {
			continue
		}
		info := WorkspaceInfo{Key: ws.Key, ClientID: ws.ClientID}
		if m, err := ws.ReadMeta(); err == nil {
			info.Path, info.RepoID, info.LastUsed = m.Path, m.RepoID, m.LastUsed
		}
		if h, err := ws.Lock().Current(); err == nil && h != nil {
			info.Locked = true
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastUsed.Before(out[j].LastUsed) })
	return out
}

func freeGB(dir string) float64 {
	var fs syscall.Statfs_t
	if syscall.Statfs(dir, &fs) != nil {
		return -1
	}
	return float64(fs.Bavail) * float64(fs.Bsize) / (1 << 30) // real free space, not du totals
}

// Prune reclaims disk. It never touches a locked workspace (a running or
// queued job, or a sync in progress) and checks real free space.
func (r Root) Prune(ctx context.Context, o PruneOptions) (*PruneResult, error) {
	if o.MaxAge <= 0 {
		o.MaxAge = 14
	}
	if o.MinFreeGB <= 0 {
		o.MinFreeGB = 50
	}
	res := &PruneResult{DryRun: o.DryRun, FreeGBStart: freeGB(r.Dir)}
	act := func(kind, target, reason string, do func() error) {
		if !o.DryRun && do != nil {
			if err := do(); err != nil {
				reason += " (failed: " + err.Error() + ")"
			}
		}
		res.Actions = append(res.Actions, PruneAction{kind, target, reason})
	}
	explicit := map[string]bool{}
	for _, k := range o.Evict {
		explicit[k] = true
	}
	cutoff := time.Now().Add(-time.Duration(o.MaxAge) * 24 * time.Hour)
	touchedRepos := map[string]bool{}
	evicted := map[string]bool{}
	evict := func(w WorkspaceInfo, reason string) {
		evicted[w.Key] = true
		touchedRepos[RepoKey(w.RepoID, w.Key)] = true
		act("workspace", w.Key+" "+w.Path, reason, func() error {
			ws, err := r.WorkspaceByKey(w.Key)
			if err != nil {
				return err
			}
			// Re-check under the lock: never delete a copy that became busy.
			sess, err := ws.Lock().Acquire("prune")
			if err != nil {
				return err
			}
			defer sess.Close()
			return os.RemoveAll(ws.Src())
		})
		if !o.DryRun {
			if ws, err := r.WorkspaceByKey(w.Key); err == nil {
				os.RemoveAll(ws.Dir)
			}
		}
	}

	all := r.Workspaces("")
	for _, w := range all {
		switch {
		case w.Locked:
			res.Kept = append(res.Kept, w.Key)
		case explicit[w.Key]:
			evict(w, "Linux worktree no longer exists")
		case w.LastUsed.Before(cutoff):
			evict(w, "unused since "+w.LastUsed.Format("2006-01-02"))
		}
	}
	// Free-space floor: least recently used first, never anything used in
	// the last hour (it is probably about to be used again).
	for _, w := range all {
		if freeGB(r.Dir) >= float64(o.MinFreeGB) || o.DryRun {
			break
		}
		if !w.Locked && !evicted[w.Key] && time.Since(w.LastUsed) > time.Hour {
			evict(w, "free space below "+itoa(o.MinFreeGB)+" GB")
		}
	}

	// Common repos: drop worktree records of evicted copies; drop a repo (and
	// its per-repo cache, e.g. Expo dev clients) only when no copy is left
	// and its cache has not been used within max-age.
	repos, _ := filepath.Glob(r.Path("repos", "*.git"))
	remaining := map[string]bool{}
	for _, w := range all {
		if !evicted[w.Key] {
			remaining[RepoKey(w.RepoID, w.Key)] = true
		}
	}
	for _, repo := range repos {
		key := strings.TrimSuffix(filepath.Base(repo), ".git")
		if !touchedRepos[key] && remaining[key] {
			continue
		}
		if remaining[key] {
			act("gc", key, "drop worktree records of evicted copies", func() error {
				_, err := runGit(ctx, gitEnv(), nil, "--git-dir="+repo, "worktree", "prune")
				if err == nil {
					_, err = runGit(ctx, gitEnv(), nil, "--git-dir="+repo, "gc", "--prune=now", "--quiet")
				}
				return err
			})
			continue
		}
		cache := r.Path("cache", "repo", key)
		if st, err := os.Stat(cache); err == nil && st.ModTime().After(cutoff) {
			continue // recently used cache (dev clients): keep the repo too
		}
		act("repo", key, "no copies left", func() error {
			os.RemoveAll(cache)
			return os.RemoveAll(repo)
		})
	}

	// xcslot's daily housekeeping (slots of deleted repositories, which the
	// eviction above creates, and extra slots idle for a day). Otherwise it
	// runs inside the first xcslot build after 24 h and delays it: 8.5 s
	// measured on 2026-12-01, deleting a 10.9 GB slot.
	if !o.DryRun {
		if x := findBin("xcslot"); x != "xcslot" {
			c := exec.CommandContext(ctx, x, "slots", "prune", "--json")
			c.Dir = os.TempDir()
			out, err := c.Output()
			var v struct {
				Summary string `json:"summary"`
			}
			json.Unmarshal(out, &v)
			if err != nil {
				act("xcslot", "slots prune", "failed: "+err.Error(), nil)
			} else if v.Summary != "" && !strings.HasPrefix(v.Summary, "Removed 0 orphaned repositories and 0 expired") {
				act("xcslot", "slots prune", v.Summary, nil)
			}
		}
	}

	// Job records, leftover secrets and finished pueue tasks.
	jobs, _ := filepath.Glob(r.Path("jobs", "j*.json"))
	old := 0
	for _, jp := range jobs {
		if st, err := os.Stat(jp); err == nil && st.ModTime().Before(cutoff) {
			old++
			if !o.DryRun {
				id := strings.TrimSuffix(filepath.Base(jp), ".json")
				os.Remove(jp)
				os.Remove(r.jobLogPath(id))
				os.Remove(r.Path("secrets", id))
			}
		}
	}
	if old > 0 {
		act("job", itoa(old)+" records", "older than "+itoa(o.MaxAge)+" days", nil)
	}
	if st, err := r.Pueue().Status(ctx); err == nil {
		done := 0
		for _, t := range st.Tasks {
			if ts, err := t.Decode(); err == nil && ts.State.Terminal() {
				done++
			}
		}
		if done > 0 {
			act("queue", itoa(done)+" finished pueue tasks", "drop from pueue state (job records keep outcomes and logs)", func() error {
				r.saveLogs(ctx, st)
				return r.Pueue().Clean(ctx)
			})
		}
	}

	// Old Mac binaries: keep the running one and anything installed recently.
	self, _ := os.Executable()
	linked, _ := os.Readlink(filepath.Join(os.Getenv("HOME"), ".local", "bin", "outboard")) // the Mac's own CLI (setup)
	bins, _ := filepath.Glob(r.Path("bin", "*", "outboard"))
	for _, b := range bins {
		st, err := os.Stat(b)
		if err != nil || b == self || b == linked || st.ModTime().After(cutoff) {
			continue
		}
		dir := filepath.Dir(b)
		act("binary", filepath.Base(dir), "not used by a recent client", func() error { return os.RemoveAll(dir) })
	}
	res.FreeGBEnd = freeGB(r.Dir)
	return res, nil
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// AutoPrune is the LaunchAgent entry point (`outboard mac prune-auto`).
func AutoPrune() int {
	root, err := Open(DefaultRootDir())
	if err != nil {
		os.Stderr.WriteString("outboard prune: " + err.Error() + "\n")
		return 1
	}
	res, err := root.Prune(context.Background(), PruneOptions{})
	if err != nil {
		os.Stderr.WriteString("outboard prune: " + err.Error() + "\n")
		return 1
	}
	b, _ := json.Marshal(struct {
		Time time.Time `json:"time"`
		*PruneResult
	}{time.Now().UTC(), res})
	os.Stdout.Write(append(b, '\n'))
	return 0
}
