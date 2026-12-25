// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package code

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/globallock"
	"forgejo.org/modules/graceful"
	"forgejo.org/modules/indexer/code/internal"
	"forgejo.org/modules/json"
	"forgejo.org/modules/log"
	"forgejo.org/modules/process"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/timeutil"

	"xorm.io/builder"
)

// Index sets (blue/green): REPO_INDEXER_SEARCH_PODS is the blue set, REPO_INDEXER_SEARCH_PODS_GREEN the green one.
// Searches go to the active set only. A rebuild empties the other set and indexes every repository into it, while
// pushes are indexed into every set that is active, rebuilding or on standby; search switches to it only once no
// repository is left to index there. Each set keeps its own index state (repo_model.WithCodeIndexSet; blue's is
// the state of an installation with one set).

const (
	SetBlue  = "blue"
	SetGreen = "green"
)

// ErrIndexSetNotReady is returned for a switch to a set that is not complete, or an action a set's state forbids.
var ErrIndexSetNotReady = errors.New("the index set is not ready for this")

// ErrUnknownIndexSet is returned for a set that isn't configured.
var ErrUnknownIndexSet = errors.New("no such index set")

// ErrIndexSetBusy is returned for an action on a set that is being emptied or whose rebuild is still queueing.
var ErrIndexSetBusy = errors.New("the index set is busy")

// ErrNoActiveIndexSet is returned for a search while no configured set is active (e.g. the active one was removed
// from the configuration).
var ErrNoActiveIndexSet = errors.New("no code index set is active")

type indexSet struct {
	name string // as configured and shown
	key  string // in the database: "" for blue
	pods []string
}

func (s indexSet) indexer() *searchPods { return podsOf(s.pods) }

// configuredSets lists the sets of REPO_INDEXER_SEARCH_PODS(_GREEN); none without search pods.
func configuredSets() []indexSet {
	if len(setting.Indexer.RepoSearchPods) == 0 {
		return nil
	}
	sets := []indexSet{{name: SetBlue, pods: setting.Indexer.RepoSearchPods}}
	if len(setting.Indexer.RepoSearchPodsGreen) > 0 {
		sets = append(sets, indexSet{name: SetGreen, key: SetGreen, pods: setting.Indexer.RepoSearchPodsGreen})
	}
	return sets
}

func findSet(name string) (indexSet, error) {
	for _, s := range configuredSets() {
		if s.name == name {
			return s, nil
		}
	}
	return indexSet{}, ErrUnknownIndexSet
}

// setStateTTL bounds how long an instance searches the set it saw last after a switch on another instance.
const setStateTTL = 5 * time.Second

// clearDelay is how long a set's clear waits before deleting anything, so that every instance has seen it is no
// longer searched nor indexed into.
var clearDelay = setStateTTL + time.Second

var setStates struct {
	sync.Mutex
	at     time.Time
	of     string            // the configured sets they were read for
	states map[string]string // by key
	warned time.Time         // when no active set was last logged
}

func forgetSetStates() {
	setStates.Lock()
	setStates.at = time.Time{}
	setStates.Unlock()
}

// statesOf returns the states of the configured sets by key, read again at most every setStateTTL.
func statesOf(ctx context.Context, sets []indexSet) (map[string]string, error) {
	setStates.Lock()
	defer setStates.Unlock()
	var of strings.Builder
	for _, s := range sets {
		of.WriteString(s.key + "\x00")
	}
	if !setStates.at.IsZero() && time.Since(setStates.at) < setStateTTL && setStates.of == of.String() {
		return setStates.states, nil
	}
	states := make(map[string]string, len(sets))
	active := false
	for _, s := range sets {
		row, err := repo_model.GetCodeIndexSet(ctx, s.key)
		if err != nil {
			return nil, err
		}
		states[s.key] = row.State
		active = active || row.State == repo_model.CodeIndexSetActive
	}
	if !active && len(sets) > 0 && time.Since(setStates.warned) >= time.Minute {
		setStates.warned = time.Now()
		log.Error("Code search: no configured index set is active, so nothing can be searched: configure the active set again, or switch to a complete one")
	}
	setStates.at, setStates.of, setStates.states = time.Now(), of.String(), states
	return states, nil
}

func activeSet(ctx context.Context) (indexSet, error) {
	sets := configuredSets()
	states, err := statesOf(ctx, sets)
	if err != nil {
		return indexSet{}, err
	}
	for _, s := range sets {
		if states[s.key] == repo_model.CodeIndexSetActive {
			return s, nil
		}
	}
	return indexSet{}, ErrNoActiveIndexSet
}

// activeIndexer is the indexer searches go to: the active set's pods, or this instance's index.
func activeIndexer(ctx context.Context) (internal.Indexer, error) {
	if len(configuredSets()) == 0 {
		return *globalIndexer.Load(), nil
	}
	s, err := activeSet(ctx)
	if err != nil {
		return nil, err
	}
	return s.indexer(), nil
}

// NoActiveSet tells if search pods are configured but none of their sets is active.
func NoActiveSet(ctx context.Context) bool {
	_, err := activeSet(ctx)
	return len(configuredSets()) > 0 && errors.Is(err, ErrNoActiveIndexSet)
}

// ActiveSetContext names the active set's index state in ctx, for readers of the index state (indexed branches).
func ActiveSetContext(ctx context.Context) context.Context {
	if s, err := activeSet(ctx); err == nil {
		return repo_model.WithCodeIndexSet(ctx, s.key)
	}
	return ctx
}

// BranchIndexed tells if branch of repo is indexed in any set that is indexed into.
func BranchIndexed(ctx context.Context, repoID int64, branch string) (bool, error) {
	sets, err := liveSets(ctx)
	if err != nil || len(sets) == 0 {
		if len(configuredSets()) > 0 {
			log.Warn("Code search: checking the deleted branch %q of repository %d in the blue set only: %v", branch, repoID, cmp.Or(err, errors.New("no set is indexed into")))
		}
		sets = []indexSet{{}} // this instance's index, or blue's state
	}
	for _, s := range sets {
		branches, err := repo_model.GetIndexerBranches(repo_model.WithCodeIndexSet(ctx, s.key), repoID)
		if err != nil {
			return false, err
		}
		if _, ok := branches[branch]; ok {
			return true, nil
		}
	}
	return false, nil
}

// liveSets are the sets pushes are indexed into: active, rebuilding or on standby.
func liveSets(ctx context.Context) ([]indexSet, error) {
	sets := configuredSets()
	states, err := statesOf(ctx, sets)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(sets, func(s indexSet) bool {
		st := states[s.key]
		return st != repo_model.CodeIndexSetActive && st != repo_model.CodeIndexSetRebuilding && st != repo_model.CodeIndexSetStandby
	}), nil
}

// indexOnSets runs a queue item on the pods: an item naming a set only there, if it is still indexed into, else
// on every live set. It returns the item to retry, if any: a failure in one set retries only that set.
func indexOnSets(ctx context.Context, item *internal.IndexerData) (*internal.IndexerData, error) {
	sets, err := liveSets(ctx)
	if err != nil {
		return item, err
	}
	var errs []error
	var failed []string
	for _, s := range sets {
		if item.Set == "" || item.Set == s.name {
			if err := s.indexer().indexOnPod(ctx, s.key, item.RepoID, item.Reindex); err != nil {
				errs, failed = append(errs, err), append(failed, s.name)
			}
		}
	}
	if len(failed) == 1 && item.Set == "" && len(sets) > 1 {
		retry := *item
		retry.Set = failed[0]
		return &retry, errors.Join(errs...)
	} else if len(failed) > 0 {
		return item, errors.Join(errs...)
	}
	return nil, nil //nolint:nilnil // nothing to retry
}

// indexedCond matches the repositories index() indexes, by REPO_INDEXER_REPO_TYPES.
func indexedCond() builder.Cond {
	types := setting.Indexer.RepoIndexerRepoTypes
	if len(types) == 0 {
		types = []string{"sources"}
	}
	cond := builder.NewCond()
	for col, typ := range map[string]string{"is_fork": "forks", "is_mirror": "mirrors", "is_template": "templates"} {
		if !slices.Contains(types, typ) {
			cond = cond.And(builder.Eq{col: false})
		}
	}
	if !slices.Contains(types, "sources") {
		cond = cond.And(builder.Or(builder.Eq{"is_fork": true}, builder.Eq{"is_mirror": true}, builder.Eq{"is_template": true}))
	}
	return cond
}

// IndexSetStatus is what the admin page shows of an index set.
type IndexSetStatus struct {
	Name  string
	State string
	Pods  int
	// Queueing tells that a rebuild is still queueing repositories; Pending is the number of repositories still
	// to index into the set, while it is rebuilding or on standby.
	Queueing bool
	Pending  int64
}

// Ready tells if search can switch to the set.
func (s *IndexSetStatus) Ready() bool {
	return (s.State == repo_model.CodeIndexSetRebuilding || s.State == repo_model.CodeIndexSetStandby) && !s.Queueing && s.Pending == 0
}

// Busy tells if no action is possible on the set until its background work is done.
func (s *IndexSetStatus) Busy() bool {
	return s.State == repo_model.CodeIndexSetClearing || s.Queueing
}

// IndexSets returns the state of each index set; nil with fewer than two.
func IndexSets(ctx context.Context) ([]*IndexSetStatus, error) {
	sets := configuredSets()
	if len(sets) < 2 {
		return nil, nil
	}
	var list []*IndexSetStatus
	for _, s := range sets {
		row, err := repo_model.GetCodeIndexSet(ctx, s.key)
		if err != nil {
			return nil, err
		}
		st := &IndexSetStatus{Name: s.name, State: row.State, Pods: len(s.pods), Queueing: row.State == repo_model.CodeIndexSetRebuilding && row.QueuedThrough >= 0}
		if st.State == repo_model.CodeIndexSetRebuilding || st.State == repo_model.CodeIndexSetStandby {
			if st.Pending, err = repo_model.CountCodeIndexPending(ctx, s.key, indexedCond()); err != nil {
				return nil, err
			}
		}
		list = append(list, st)
	}
	return list, nil
}

func twoSets(name string) (indexSet, error) {
	s, err := findSet(name)
	if err != nil || len(configuredSets()) < 2 {
		return indexSet{}, ErrUnknownIndexSet
	}
	return s, nil
}

// StartRebuild empties set, which must not be the active one, and queues every repository to be indexed into it,
// in the background; search keeps answering from the active set. record runs in the transaction that starts it.
func StartRebuild(ctx context.Context, name string, record func(context.Context) error) error {
	return startClearing(ctx, name, true, record)
}

// EmptySet empties set, which must not be the active one, in the background; nothing is indexed into it until it
// is rebuilt. record runs in the transaction that starts it.
func EmptySet(ctx context.Context, name string, record func(context.Context) error) error {
	return startClearing(ctx, name, false, record)
}

func setWorkKey(s indexSet) string { return "code_search_set_work_" + s.name }

// startClearing takes the set's work lock (held by its clear and a rebuild's queueing, so a second action waits
// for them) and starts the work in the background with it.
func startClearing(ctx context.Context, name string, rebuild bool, record func(context.Context) error) error {
	s, err := twoSets(name)
	if err != nil {
		return err
	}
	locked, held, release, err := globallock.TryLock(graceful.GetManager().ShutdownContext(), setWorkKey(s))
	if err != nil || !locked {
		release()
		if err != nil {
			return err
		}
		return ErrIndexSetBusy
	}
	row, err := repo_model.GetCodeIndexSet(ctx, s.key)
	if err != nil {
		release()
		return err
	} else if row.State == repo_model.CodeIndexSetClearing || (row.State == repo_model.CodeIndexSetRebuilding && row.QueuedThrough >= 0) {
		release() // stopped part way (a restart): the pod check resumes it
		return ErrIndexSetBusy
	}
	if ok, err := repo_model.StartCodeIndexSetClear(ctx, s.key, rebuild, record); err != nil || !ok {
		release()
		if err != nil {
			return err
		}
		return ErrIndexSetNotReady // it is the active one
	}
	forgetSetStates()
	go runSetWork(held, release, s)
	return nil
}

// runSetWork does what the set's row says is left to do, holding its work lock until it is done.
func runSetWork(held context.Context, release globallock.ReleaseFunc, s indexSet) {
	defer release()
	ctx, _, finished := process.GetManager().AddTypedContext(held, "Code search: index set "+s.name, process.SystemProcessType, true)
	defer finished()
	if err := setWork(ctx, s); err != nil && ctx.Err() == nil {
		log.Error("Code search: index set %s: %v", s.name, err)
	}
}

// setWork empties a clearing set (every repository its pods hold and its index state), then marks it idle or
// rebuilding, and queues the repositories of a rebuilding set from where its queueing stopped. Pushes aren't
// indexed into a set that is being emptied, so nothing is written there meanwhile.
func setWork(ctx context.Context, s indexSet) error {
	row, err := repo_model.GetCodeIndexSet(ctx, s.key)
	if err != nil {
		return err
	}
	if row.State == repo_model.CodeIndexSetClearing {
		select {
		case <-time.After(clearDelay):
		case <-ctx.Done():
			return ctx.Err()
		}
		p := s.indexer()
		for _, pod := range p.pods {
			var resp podListResponse
			if err := p.call(ctx, pod, "list", struct{}{}, &resp); err != nil {
				return err
			}
			for _, id := range resp.RepoIDs {
				if err := p.call(ctx, pod, "delete", podRepoRequest{RepoID: id}, nil); err != nil {
					return err
				}
			}
		}
		if err := repo_model.DeleteCodeIndexSetRows(ctx, s.key); err != nil {
			return err
		}
		row.State = repo_model.CodeIndexSetIdle
		if row.Rebuild {
			row.State = repo_model.CodeIndexSetRebuilding
		}
		if ok, err := repo_model.SetCodeIndexSetState(ctx, s.key, []string{repo_model.CodeIndexSetClearing}, row.State); err != nil || !ok {
			return err
		}
		forgetSetStates()
		row.QueuedThrough = 0
	}
	if row.State != repo_model.CodeIndexSetRebuilding || row.QueuedThrough < 0 {
		return nil
	}
	stopped := false
	_, err = reindexRepos(ctx, s.name, row.QueuedThrough, func(int64) bool { return true }, func(through int64) error {
		ok, err := repo_model.SetCodeIndexSetQueued(ctx, s.key, through)
		stopped = !ok
		return err
	})
	if err != nil || stopped {
		return err
	}
	_, err = repo_model.SetCodeIndexSetQueued(ctx, s.key, -1)
	return err
}

// SwitchSet makes search answer from set, once it is complete; the set searched until now stays on standby and
// keeps being indexed into until it is emptied. record runs in the transaction that switches.
func SwitchSet(ctx context.Context, name string, record func(context.Context) error) error {
	s, err := twoSets(name)
	if err != nil {
		return err
	}
	pending, err := repo_model.CountCodeIndexPending(ctx, s.key, indexedCond())
	if err != nil {
		return err
	} else if pending > 0 {
		return ErrIndexSetNotReady
	}
	var others []string
	for _, o := range configuredSets() {
		if o.key != s.key {
			others = append(others, o.key)
		}
	}
	ok, err := repo_model.SwitchCodeIndexSet(ctx, s.key, others, record)
	if err != nil {
		return err
	} else if !ok {
		return ErrIndexSetNotReady
	}
	forgetSetStates()
	return nil
}

// reindexRepos queues every repository after afterID that isn't empty or trashed and that want accepts for a full
// reindex in set ("": every live set), calls page (if not nil) with the last ID of each page queued, and returns
// how many it queued.
func reindexRepos(ctx context.Context, set string, afterID int64, want func(id int64) bool, page func(through int64) error) (int, error) {
	n := 0
	for {
		var ids []int64
		if err := db.GetEngine(ctx).Table("repository").Where("id > ? AND is_empty = ? AND trashed_unix = 0", afterID, false).
			Cols("id").OrderBy("id").Limit(1000).Find(&ids); err != nil {
			return n, err
		}
		if len(ids) == 0 {
			return n, nil
		}
		for _, id := range ids {
			if !want(id) {
				continue
			}
			if err := push(&internal.IndexerData{RepoID: id, Reindex: true, Set: set}); err != nil {
				return n, err
			}
			n++
		}
		afterID = ids[len(ids)-1]
		if page != nil {
			if err := page(afterID); err != nil {
				return n, err
			}
		}
	}
}

// podWatchInterval is how often each instance asks the pods whether they started empty, reports its pod lists and
// resumes the work of a set that stopped part way.
var podWatchInterval = time.Minute

// podListSettle is how long a pod list must be the only one reported before its repositories are queued for their
// new pods: during a rolling upgrade instances with the old and the new list run side by side.
var podListSettle = 3 * time.Minute

func watchPods(ctx context.Context) {
	ticker := time.NewTicker(podWatchInterval)
	defer ticker.Stop()
	for {
		if err := checkPods(ctx); err != nil && ctx.Err() == nil {
			log.Warn("Code search: checking the search pods: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// checkPods resumes the work of a set that stopped part way (a restart), and, for every live set, reports this
// instance's pod list and queues the repositories that belong to a pod that started with an empty index (once
// per start of the pod) and, once a changed pod list has settled, those that now belong to another pod. The
// instances take turns.
func checkPods(ctx context.Context) error {
	held, release, err := globallock.Lock(ctx, "code_search_pod_watch")
	defer release()
	if err != nil {
		return err
	}
	for _, s := range configuredSets() {
		row, err := repo_model.GetCodeIndexSet(held, s.key)
		if err != nil {
			return err
		}
		if row.State == repo_model.CodeIndexSetClearing || (row.State == repo_model.CodeIndexSetRebuilding && row.QueuedThrough >= 0) {
			if locked, work, release, err := globallock.TryLock(graceful.GetManager().ShutdownContext(), setWorkKey(s)); err == nil && locked {
				log.Info("Code search: resuming the work of index set %s", s.name)
				go runSetWork(work, release, s)
			} else {
				release()
			}
		}
	}
	sets, err := liveSets(held)
	if err != nil {
		return err
	}
	var errs []error
	for _, s := range sets {
		errs = append(errs, checkSetPods(held, s))
	}
	return errors.Join(errs...)
}

type podListReport struct{ First, Last int64 }

func checkSetPods(ctx context.Context, s indexSet) error {
	row, err := repo_model.GetCodeIndexSet(ctx, s.key)
	if err != nil {
		return err
	}
	p := s.indexer()
	var handled []string
	_ = json.Unmarshal([]byte(row.Pods), &handled)
	generations := map[string]string{}
	_ = json.Unmarshal([]byte(row.Generations), &generations)
	reports := map[string]podListReport{}
	_ = json.Unmarshal([]byte(row.PodReports), &reports)

	// this instance's list is acted on once it has been reported alone for podListSettle
	now, settle := int64(timeutil.TimeStampNow()), int64(podListSettle/time.Second)
	key := strings.Join(p.pods, ",")
	for k, r := range reports {
		if now-r.Last > 2*settle+60 {
			delete(reports, k) // no instance uses it any more
		}
	}
	mine := reports[key]
	if mine.First == 0 {
		mine.First = now
	}
	mine.Last = now
	reports[key] = mine
	settled := now-mine.First >= settle
	for k, r := range reports {
		if k != key && now-r.Last < settle {
			settled = false
		}
	}

	switch {
	case slices.Equal(handled, p.pods):
		// pods that started empty and weren't seen so since they started
		empty := map[string]bool{}
		for _, pod := range p.pods {
			var st podStateResponse
			if err := p.call(ctx, pod, "state", struct{}{}, &st); err != nil {
				// asked again at the next check; this instance's list report is kept all the same, or another
				// list would look settled while this one is still in use
				reps, _ := json.Marshal(reports)
				return errors.Join(err, repo_model.SetCodeIndexSetPods(ctx, s.key, row.Pods, row.Generations, string(reps)))
			}
			if st.Empty && generations[pod] != st.Generation {
				empty[pod] = true
			}
			if st.Empty {
				generations[pod] = st.Generation
			}
		}
		if len(empty) > 0 {
			n, err := reindexRepos(ctx, s.name, 0, func(id int64) bool { return empty[p.pod(id)] }, nil)
			if err != nil {
				return err
			}
			log.Info("Code search: queued %d repositories for the empty pods of index set %s", n, s.name)
		}
	case settled && len(handled) > 0:
		old := &searchPods{pods: handled}
		n, err := reindexRepos(ctx, s.name, 0, func(id int64) bool { return old.pod(id) != p.pod(id) }, nil)
		if err != nil {
			return err
		}
		log.Info("Code search: queued %d repositories for their new pods of index set %s", n, s.name)
		handled = p.pods
	case settled:
		handled = p.pods // the first list: every repository is indexed where it belongs
	}
	pods, _ := json.Marshal(handled)
	gens, _ := json.Marshal(generations)
	reps, _ := json.Marshal(reports)
	return repo_model.SetCodeIndexSetPods(ctx, s.key, string(pods), string(gens), string(reps))
}
