package btree

import (
	"fmt"
	"math/rand/v2"
	"strconv"
	"testing"
)

// valueRefs models a pool of value occurrences. Every inserted value starts
// with one reference owned by the map. The Copy callback acquires an extra
// reference for each copy-on-write copied occurrence and the Release callback
// returns one reference. When every map and clone has been released, every
// value counter must be back to zero.
type valueRefs struct {
	refs map[string]int
}

func newValueRefs() *valueRefs {
	return &valueRefs{refs: make(map[string]int)}
}

func (r *valueRefs) acquire(value string) {
	r.refs[value]++
}

func (r *valueRefs) release(value string) {
	r.refs[value]--
}

func (r *valueRefs) count(value string) int {
	return r.refs[value]
}

func (r *valueRefs) assertAllZero(t *testing.T) {
	t.Helper()
	for value, count := range r.refs {
		if count != 0 {
			t.Errorf("value %q reference count = %d, want 0 (release not balanced)", value, count)
		}
	}
}

// newReleaseTestMap builds a map with keys/values 0..n-1 where the value for
// key i is strconv.Itoa(i). Each insertion acquires one reference.
func newReleaseTestMap(n int, refs *valueRefs, withCopy bool) *Map[int, string] {
	opts := MapOptions[int, string]{Release: refs.release}
	if withCopy {
		opts.Copy = func(value string) string {
			refs.acquire(value)
			return value
		}
	}
	m := NewMapOptions(opts)
	for i := range n {
		value := strconv.Itoa(i)
		refs.acquire(value)
		m.Set(i, value)
	}
	return m
}

func drainExtractCount(s Extract2[int, string]) int {
	var count int
	s.All()(func(int, string) bool {
		count++
		return true
	})
	return count
}

// TestDrainAtOutOfRangeDoesNotPanic verifies that DrainAt normalizes indices
// outside the current length instead of producing a negative range.
func TestDrainAtOutOfRangeDoesNotPanic(t *testing.T) {
	refs := newValueRefs()
	m := newReleaseTestMap(100, refs, false)

	for _, opts := range []DrainOptions{
		{NoReturn: true},
		{},
	} {
		s := m.DrainAtOptions(500, 50, opts)
		if s.Len() != 0 {
			t.Fatalf("out-of-range DrainAt Len() = %d, want 0", s.Len())
		}
		s = m.DrainAtOptions(-5, -3, opts)
		if s.Len() != 0 {
			t.Fatalf("negative DrainAt Len() = %d, want 0", s.Len())
		}
	}
	if m.Len() != 100 {
		t.Fatalf("out-of-range drains changed Len() to %d, want 100", m.Len())
	}
	m.Release()
	refs.assertAllZero(t)
}

// TestDrainNoReturnRelease verifies that Drain with NoReturn removes the range
// while returning an empty extract (the pinned Len==0 contract) and returns
// every discarded value to the configured Release callback.
func TestDrainNoReturnRelease(t *testing.T) {
	cases := []struct {
		name  string
		n     int
		start int
		count int
	}{
		{name: "root-leaf", n: 40, start: 5, count: 10},
		{name: "root-leaf-full", n: 40, start: 0, count: 40},
		{name: "leaf-range", n: 2000, start: 500, count: 400},
		{name: "fanout-boundary", n: 2000, start: 63, count: 64},
		{name: "subtree-take", n: 2000, start: 100, count: 200},
		{name: "tail-range", n: 2000, start: 1900, count: 100},
		{name: "full-range", n: 2000, start: 0, count: 2000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			refs := newValueRefs()
			m := newReleaseTestMap(tc.n, refs, false)

			s := m.DrainAtOptions(tc.start, tc.count, DrainOptions{NoReturn: true})
			if s.Len() != 0 {
				t.Fatalf("NoReturn extract Len() = %d, want 0", s.Len())
			}
			if got := drainExtractCount(s); got != 0 {
				t.Fatalf("NoReturn extract iterated %d items, want 0", got)
			}
			if want := tc.n - tc.count; m.Len() != want {
				t.Fatalf("map Len() = %d, want %d", m.Len(), want)
			}
			m.tree.Sane(nil)

			for key := tc.start; key < tc.start+tc.count; key++ {
				if got := refs.count(strconv.Itoa(key)); got != 0 {
					t.Errorf("drained key %d refs = %d, want 0", key, got)
				}
			}
			for key := 0; key < tc.n; key++ {
				if key >= tc.start && key < tc.start+tc.count {
					continue
				}
				if got := refs.count(strconv.Itoa(key)); got != 1 {
					t.Errorf("retained key %d refs = %d, want 1", key, got)
				}
			}

			m.Release()
			refs.assertAllZero(t)
		})
	}
}

// TestDrainKeyRangeNoReturnRelease verifies the key-range Drain wrapper with
// NoReturn releases the evicted values.
func TestDrainKeyRangeNoReturnRelease(t *testing.T) {
	refs := newValueRefs()
	m := newReleaseTestMap(1000, refs, false)

	s := m.DrainOptions(200, 800, DrainOptions{NoReturn: true})
	if s.Len() != 0 {
		t.Fatalf("NoReturn key-range extract Len() = %d, want 0", s.Len())
	}
	if m.Len() != 400 {
		t.Fatalf("map Len() = %d, want 400", m.Len())
	}
	m.tree.Sane(nil)
	for key := 200; key < 800; key++ {
		if got := refs.count(strconv.Itoa(key)); got != 0 {
			t.Errorf("drained key %d refs = %d, want 0", key, got)
		}
	}
	m.Release()
	refs.assertAllZero(t)
}

// TestDrainNoReturnCOWClone is the two-session scenario: one clone drains a
// range with NoReturn while the other clone keeps sharing the copy-on-write
// structure. The untouched clone must keep every item, tree integrity must
// hold, and every pooled occurrence must balance to zero after both trees are
// released.
func TestDrainNoReturnCOWClone(t *testing.T) {
	cases := []struct {
		name   string
		n      int
		start  int
		count  int
		mutate bool
	}{
		{name: "small-full-shared-root", n: 128, start: 0, count: 128},
		{name: "small-partial-shared", n: 128, start: 10, count: 60},
		{name: "small-partial-cow", n: 128, start: 30, count: 40, mutate: true},
		{name: "medium-full-shared-root", n: 1000, start: 0, count: 1000},
		{name: "medium-headline-range", n: 1000, start: 100, count: 200},
		{name: "medium-range-cow-clone", n: 1000, start: 100, count: 200, mutate: true},
		{name: "medium-wide-cow", n: 1000, start: 300, count: 500, mutate: true},
		{name: "medium-tail-shared", n: 1000, start: 600, count: 300},
		{name: "large-multi-subtree", n: 2000, start: 250, count: 700, mutate: true},
		{name: "large-first-item", n: 2000, start: 0, count: 1},
		{name: "large-last-item-cow", n: 2000, start: 1999, count: 1, mutate: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			refs := newValueRefs()
			m := newReleaseTestMap(tc.n, refs, true)
			m2 := m.Clone()

			if tc.mutate {
				for i := 0; i < 40; i++ {
					key := i * tc.n / 40
					if value, ok := m2.LookupMut(key); !ok || value != strconv.Itoa(key) {
						t.Fatalf("pre-drain LookupMut(%d) = %q,%v", key, value, ok)
					}
				}
			}

			s := m.DrainAtOptions(tc.start, tc.count, DrainOptions{NoReturn: true})
			if s.Len() != 0 {
				t.Fatalf("NoReturn extract Len() = %d, want 0", s.Len())
			}
			if want := tc.n - tc.count; m.Len() != want {
				t.Fatalf("draining clone Len() = %d, want %d", m.Len(), want)
			}

			// The other session must still own every original object.
			for key := range tc.n {
				value, ok := m2.Lookup(key)
				if !ok || value != strconv.Itoa(key) {
					t.Fatalf("clone m2 corrupted at key %d: ok=%v value=%q", key, ok, value)
				}
			}
			m.tree.Sane(nil)
			m2.tree.Sane(nil)

			m.Release()
			m2.Release()
			refs.assertAllZero(t)
		})
	}
}

// TestDrainReturnTransfersOwnership checks the other side of the table: when
// NoReturn is false the drained values are handed to the caller and the tree
// must not release them. The caller returns the extracted values to the pool,
// after which releasing the tree balances every reference.
func TestDrainReturnTransfersOwnership(t *testing.T) {
	refs := newValueRefs()
	m := newReleaseTestMap(800, refs, false)

	s := m.DrainAtOptions(100, 200, DrainOptions{})
	if s.Len() != 200 {
		t.Fatalf("extract Len() = %d, want 200", s.Len())
	}
	var keys []int
	var values []string
	for key, value := range s.All() {
		keys = append(keys, key)
		values = append(values, value)
	}
	if len(keys) != 200 {
		t.Fatalf("iterated %d items, want 200", len(keys))
	}
	for i, key := range keys {
		if key != 100+i || values[i] != strconv.Itoa(key) {
			t.Fatalf("extracted item %d = (%d,%q), want (%d,%q)", i, key, values[i], 100+i, strconv.Itoa(100+i))
		}
	}
	if m.Len() != 600 {
		t.Fatalf("map Len() = %d, want 600", m.Len())
	}
	m.tree.Sane(nil)

	// The tree transferred these occurrences to the caller; it must not have
	// invoked the release callback for them.
	for key := 100; key < 300; key++ {
		if got := refs.count(strconv.Itoa(key)); got != 1 {
			t.Fatalf("transferred key %d refs = %d, want 1 (tree must not release)", key, got)
		}
	}

	// Caller returns the extracted objects to the pool.
	for _, value := range values {
		refs.release(value)
	}
	m.Release()
	refs.assertAllZero(t)
}

// TestDrainFullReturnTransfersRootSubtree covers the index==0 && count==Len
// shortcut that hands the whole root node to the extract.
func TestDrainFullReturnTransfersRootSubtree(t *testing.T) {
	refs := newValueRefs()
	m := newReleaseTestMap(300, refs, false)

	s := m.DrainAtOptions(0, 300, DrainOptions{})
	if s.Len() != 300 {
		t.Fatalf("full extract Len() = %d, want 300", s.Len())
	}
	var releasedByCaller int
	for value := range s.Values() {
		if value == "" {
			t.Fatal("unexpected empty value in full drain extract")
		}
		refs.release(value)
		releasedByCaller++
	}
	if releasedByCaller != 300 {
		t.Fatalf("caller released %d values, want 300", releasedByCaller)
	}
	if m.Len() != 0 {
		t.Fatalf("map Len() = %d, want 0", m.Len())
	}
	m.Release()
	refs.assertAllZero(t)
}

// TestActionDeleteRelease verifies that Map.Action with ActionDelete returns
// the deleted value through the Release callback on both the in-place leaf
// fast path and the standard Delete fallback.
func TestActionDeleteRelease(t *testing.T) {
	cases := []struct {
		name     string
		n        int
		mode     string
		evenOnly bool
	}{
		{name: "even-ascending-inplace", n: 2000, mode: "asc", evenOnly: true},
		{name: "even-random-order", n: 1000, mode: "random", evenOnly: true},
		{name: "delete-all", n: 128, mode: "asc", evenOnly: false},
		{name: "small-random-all", n: 97, mode: "random", evenOnly: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			refs := newValueRefs()
			m := newReleaseTestMap(tc.n, refs, false)

			var keys []int
			if tc.mode == "random" {
				rng := rand.New(rand.NewPCG(1, 2))
				keys = rng.Perm(tc.n)
			} else {
				for i := range tc.n {
					keys = append(keys, i)
				}
			}
			deleted := 0
			for _, key := range keys {
				if tc.evenOnly && key%2 != 0 {
					continue
				}
				m.Action(key, func(value string) (string, Action) {
					if value != strconv.Itoa(key) {
						t.Errorf("Action(%d) received value %q", key, value)
					}
					return value, ActionDelete
				})
				deleted++
			}

			wantLen := tc.n - deleted
			if m.Len() != wantLen {
				t.Fatalf("map Len() = %d, want %d", m.Len(), wantLen)
			}
			m.tree.Sane(nil)

			for key := range tc.n {
				isDeleted := !tc.evenOnly || key%2 == 0
				want := 1
				if isDeleted {
					want = 0
				}
				if got := refs.count(strconv.Itoa(key)); got != want {
					t.Errorf("key %d refs = %d, want %d", key, got, want)
				}
			}

			m.Release()
			refs.assertAllZero(t)
		})
	}
}

// TestActionDeleteCOWClone verifies ActionDelete on a copy-on-write clone
// releases exactly the occurrences it discards while the original clone keeps
// all data, and that both releases balance the pooled references to zero.
func TestActionDeleteCOWClone(t *testing.T) {
	refs := newValueRefs()
	m := newReleaseTestMap(1000, refs, true)
	m2 := m.Clone()

	for key := 0; key < 1000; key += 2 {
		m2.Action(key, func(value string) (string, Action) {
			return value, ActionDelete
		})
	}

	if m2.Len() != 500 {
		t.Fatalf("mutated clone Len() = %d, want 500", m2.Len())
	}
	for key := range 1000 {
		value, ok := m.Lookup(key)
		if !ok || value != strconv.Itoa(key) {
			t.Fatalf("original clone corrupted at key %d: ok=%v value=%q", key, ok, value)
		}
	}
	m.tree.Sane(nil)
	m2.tree.Sane(nil)

	m.Release()
	m2.Release()
	refs.assertAllZero(t)
}

// TestDrainNoReturnRepeatedCleanups runs several NoReturn drains against one
// long-lived map the way a cache cleanup loop would, interleaving further
// inserts, and checks the tree stays sane and every reference balances.
func TestDrainNoReturnRepeatedCleanups(t *testing.T) {
	refs := newValueRefs()
	m := newReleaseTestMap(1000, refs, true)

	// Repeatedly evict the front of the index space with NoReturn drains.
	for round := 0; round < 10; round++ {
		s := m.DrainAtOptions(0, 50, DrainOptions{NoReturn: true})
		if s.Len() != 0 {
			t.Fatalf("round %d: NoReturn Len() = %d want 0", round, s.Len())
		}
		m.tree.Sane(nil)
		// Refill with fresh objects under new keys to mimic new sessions.
		for i := 0; i < 50; i++ {
			key := 10000 + round*100 + i
			value := fmt.Sprintf("session-%d-%d", round, i)
			refs.acquire(value)
			m.Set(key, value)
		}
		m.tree.Sane(nil)
	}

	m.Release()
	refs.assertAllZero(t)
}
