// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package code

import (
	"context"
	"errors"
	"slices"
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

var setStates struct {
	sync.Mutex
	at     time.Time
	states map[string]string // by key
}

func forgetSetStates() {
	setStates.Lock()
	setStates.at = time.Time{}
	setStates.Unlock()
}

// stateOf returns the states of the configured sets by key; with one set, blue is active without a query.
func statesOf(ctx context.Context, sets []indexSet) (map[string]string, error) {
	if len(sets) < 2 {
		return map[string]string{"": repo_model.CodeIndexSetActive}, nil
	}
	setStates.Lock()
	defer setStates.Unlock()
	if !setStates.at.IsZero() && time.Since(setStates.at) < setStateTTL {
		return setStates.states, nil
	}
	states := make(map[string]string, len(sets))
	for _, s := range sets {
		row, err := repo_model.GetCodeIndexSet(ctx, s.key)
		if err != nil {
			return nil, err
		}
		states[s.key] = row.State
	}
	setStates.at, setStates.states = time.Now(), states
	return states, nil
}

// activeIndexer is the indexer searches go to: the active set's pods, or this instance's index.
func activeIndexer(ctx context.Context) (internal.Indexer, error) {
	sets := configuredSets()
	if len(sets) == 0 {
		return *globalIndexer.Load(), nil
	}
	states, err := statesOf(ctx, sets)
	if err != nil {
		return nil, err
	}
	for _, s := range sets {
		if states[s.key] == repo_model.CodeIndexSetActive {
			return s.indexer(), nil
		}
	}
	return sets[0].indexer(), nil
}

// ActiveSetContext names the active set's index state in ctx, for readers of the index state (indexed branches).
func ActiveSetContext(ctx context.Context) context.Context {
	sets := configuredSets()
	states, err := statesOf(ctx, sets)
	if err != nil || len(sets) < 2 {
		return ctx
	}
	for _, s := range sets {
		if states[s.key] == repo_model.CodeIndexSetActive {
			return repo_model.WithCodeIndexSet(ctx, s.key)
		}
	}
	return ctx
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
// on every live set.
func indexOnSets(ctx context.Context, item *internal.IndexerData) error {
	sets, err := liveSets(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, s := range sets {
		if item.Set == "" || item.Set == s.name {
			errs = append(errs, s.indexer().indexOnPod(ctx, s.key, item.RepoID, item.Reindex))
		}
	}
	return errors.Join(errs...)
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
	// Pending is the number of repositories still to index into the set, while it is rebuilding.
	Pending int64
}

// Ready tells if search can switch to the set.
func (s *IndexSetStatus) Ready() bool {
	return (s.State == repo_model.CodeIndexSetRebuilding || s.State == repo_model.CodeIndexSetStandby) && s.Pending == 0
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
		st := &IndexSetStatus{Name: s.name, State: row.State, Pods: len(s.pods)}
		if st.State == repo_model.CodeIndexSetRebuilding || st.State == repo_model.CodeIndexSetStandby {
			if st.Pending, err = repo_model.CountCodeIndexPending(ctx, s.key, indexedCond()); err != nil {
				return nil, err
			}
		}
		list = append(list, st)
	}
	return list, nil
}

// inactiveSet is the configured set name, if it isn't the active one.
func inactiveSet(ctx context.Context, name string) (indexSet, error) {
	s, err := findSet(name)
	if err != nil || len(configuredSets()) < 2 {
		return indexSet{}, ErrUnknownIndexSet
	}
	row, err := repo_model.GetCodeIndexSet(ctx, s.key)
	if err != nil {
		return indexSet{}, err
	} else if row.State == repo_model.CodeIndexSetActive {
		return indexSet{}, ErrIndexSetNotReady
	}
	return s, nil
}

var nonActiveStates = []string{repo_model.CodeIndexSetIdle, repo_model.CodeIndexSetClearing, repo_model.CodeIndexSetRebuilding, repo_model.CodeIndexSetStandby}

// StartRebuild empties set, which must not be the active one, and queues every repository to be indexed into it,
// in the background; search keeps answering from the active set.
func StartRebuild(ctx context.Context, name string) error {
	return startClearing(ctx, name, true)
}

// EmptySet empties set, which must not be the active one, in the background; nothing is indexed into it until it
// is rebuilt.
func EmptySet(ctx context.Context, name string) error {
	return startClearing(ctx, name, false)
}

func startClearing(ctx context.Context, name string, rebuild bool) error {
	s, err := inactiveSet(ctx, name)
	if err != nil {
		return err
	}
	if ok, err := repo_model.SetCodeIndexSetState(ctx, s.key, nonActiveStates, repo_model.CodeIndexSetClearing); err != nil {
		return err
	} else if !ok {
		return ErrIndexSetNotReady // it became the active one meanwhile
	}
	forgetSetStates()
	go graceful.GetManager().RunWithShutdownContext(func(ctx context.Context) {
		ctx, _, finished := process.GetManager().AddTypedContext(ctx, "Code search: empty index set "+s.name, process.SystemProcessType, true)
		defer finished()
		if err := clearSet(ctx, s, rebuild); err != nil {
			log.Error("Code search: emptying index set %s: %v", s.name, err)
		}
	})
	return nil
}

// clearSet deletes every repository the set's pods hold and the set's index state, then marks it idle, or, to
// rebuild it, rebuilding and queues every repository for it. Pushes aren't indexed into a set that is being
// emptied, so nothing is written there meanwhile.
func clearSet(ctx context.Context, s indexSet, rebuild bool) error {
	// one clear per set at a time; a second one (e.g. a retry of a stuck "clearing" set) leaves it to the first
	locked, ctx, release, err := globallock.TryLock(ctx, "code_search_set_clear_"+s.name)
	defer release()
	if err != nil || !locked {
		return err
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
	state := repo_model.CodeIndexSetIdle
	if rebuild {
		state = repo_model.CodeIndexSetRebuilding
	}
	if ok, err := repo_model.SetCodeIndexSetState(ctx, s.key, []string{repo_model.CodeIndexSetClearing}, state); err != nil || !ok {
		return err // another action took the set over
	}
	forgetSetStates()
	if !rebuild {
		return nil
	}
	_, err = reindexRepos(ctx, s.name, func(int64) bool { return true })
	return err
}

// SwitchSet makes search answer from set, once it is complete; the set searched until now stays on standby and
// keeps being indexed into until it is emptied.
func SwitchSet(ctx context.Context, name string) error {
	s, err := findSet(name)
	if err != nil || len(configuredSets()) < 2 {
		return ErrUnknownIndexSet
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
	ok, err := repo_model.SwitchCodeIndexSet(ctx, s.key, others)
	if err != nil {
		return err
	} else if !ok {
		return ErrIndexSetNotReady
	}
	forgetSetStates()
	return nil
}

// reindexRepos queues every repository that isn't empty or trashed and that want accepts for a full reindex in
// set ("": every live set), and returns how many.
func reindexRepos(ctx context.Context, set string, want func(id int64) bool) (int, error) {
	n := 0
	for afterID := int64(0); ; {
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
	}
}

// podWatchInterval is how often one instance asks the pods whether they started empty and compares the pod lists.
var podWatchInterval = time.Minute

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

// checkPods queues, for every live set, the repositories that belong to a pod that started with an empty index
// (once per start of the pod), and, when the set's pod list changed, those that now belong to another pod. One
// instance does it at a time.
func checkPods(ctx context.Context) error {
	locked, held, release, err := globallock.TryLock(ctx, "code_search_pod_watch")
	defer release()
	if err != nil || !locked {
		return err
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

func checkSetPods(ctx context.Context, s indexSet) error {
	row, err := repo_model.GetCodeIndexSet(ctx, s.key)
	if err != nil {
		return err
	}
	p := s.indexer()
	var oldPods []string
	_ = json.Unmarshal([]byte(row.Pods), &oldPods)
	generations := map[string]string{}
	_ = json.Unmarshal([]byte(row.Generations), &generations)

	// pods that started empty and weren't seen so since they started
	empty := map[string]bool{}
	for _, pod := range p.pods {
		var st podStateResponse
		if err := p.call(ctx, pod, "state", struct{}{}, &st); err != nil {
			return err // asked again at the next check
		}
		if st.Empty && generations[pod] != st.Generation {
			empty[pod] = true
		}
		if st.Empty {
			generations[pod] = st.Generation
		}
	}
	moved := len(oldPods) > 0 && !slices.Equal(oldPods, p.pods)
	if moved || len(empty) > 0 {
		old := &searchPods{pods: oldPods}
		n, err := reindexRepos(ctx, s.name, func(id int64) bool {
			return empty[p.pod(id)] || (moved && old.pod(id) != p.pod(id))
		})
		if err != nil {
			return err
		}
		log.Info("Code search: queued %d repositories for their pods of index set %s", n, s.name)
	}
	pods, _ := json.Marshal(p.pods)
	gens, _ := json.Marshal(generations)
	return repo_model.SetCodeIndexSetPods(ctx, s.key, string(pods), string(gens))
}
