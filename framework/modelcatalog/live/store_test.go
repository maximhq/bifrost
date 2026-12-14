package live

import (
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/livestore"
)

// BenchmarkLiveModelCacheUpsert measures refresh-time copying and generation bookkeeping without provider or database latency.
func BenchmarkLiveModelCacheUpsert(b *testing.B) {
	for _, count := range []int{1, 100, 1000} {
		b.Run(fmt.Sprintf("models=%d", count), func(b *testing.B) {
			store := newTestStore(b)
			models := make([]string, count)
			for i := range models {
				models[i] = fmt.Sprintf("model-%d", i)
			}
			b.ReportAllocs()
			for b.Loop() {
				store.Upsert(schemas.OpenAI, "key", false, models, nil)
			}
		})
	}
}

// TestPutIfCurrent fences a stale database read and leaves entries the snapshot does not hold.
func TestPutIfCurrent(t *testing.T) {
	for _, mutation := range []string{"none", "write", "invalidate", "other provider"} {
		t.Run(mutation, func(t *testing.T) {
			s := newTestStore(t)
			s.Upsert(openai, "one", false, []string{"old"}, nil)
			s.Upsert(openai, "one", true, []string{"old-raw"}, nil)
			s.Upsert(openai, "two", false, []string{"other-key"}, nil)
			s.Upsert(anthropic, "one", false, []string{"other-provider"}, nil)
			version := s.Version(openai)
			switch mutation {
			case "write":
				s.Upsert(openai, "one", false, []string{"newer"}, nil)
			case "invalidate":
				s.Invalidate(openai, "one")
			case "other provider":
				s.Upsert(anthropic, "one", false, []string{"other-provider"}, nil)
			}
			before := s.WriteGen()
			replaced := s.PutIfCurrent(openai, map[Key]Entry{
				{Provider: openai, KeyID: "one"}: {Models: []string{"loaded"}, Created: map[string]int64{"loaded": 42}},
			}, version)
			want := mutation == "none" || mutation == "other provider"
			if replaced != want {
				t.Fatalf("replacement = %t, want %t", replaced, want)
			}
			if replaced {
				if got := s.ModelsForProvider(openai); !slices.Equal(got, []string{"loaded", "other-key"}) {
					t.Fatalf("snapshot entry was not applied: %v", got)
				}
				if s.CreatedForProvider(openai, false)["loaded"] != 42 {
					t.Fatal("snapshot entry lost its creation times")
				}
				if got := s.UnfilteredModelsForProvider(openai); !slices.Equal(got, []string{"old-raw"}) {
					t.Fatalf("an entry the snapshot does not hold was dropped: %v", got)
				}
				if s.WriteGen() <= before {
					t.Fatal("replacement did not invalidate composed model lookups")
				}
			} else {
				if s.WriteGen() != before {
					t.Fatal("rejected stale replacement changed the cache")
				}
				wantModels, wantRaw := []string{"newer", "other-key"}, []string{"old-raw"}
				if mutation == "invalidate" {
					wantModels, wantRaw = []string{"other-key"}, nil
				}
				if got := s.ModelsForProvider(openai); !slices.Equal(got, wantModels) {
					t.Fatalf("rejected replacement changed filtered models: %v", got)
				}
				if got := s.UnfilteredModelsForProvider(openai); !slices.Equal(got, wantRaw) {
					t.Fatalf("rejected replacement changed unfiltered models: %v", got)
				}
			}
			if got := s.ModelsForProvider(anthropic); !slices.Equal(got, []string{"other-provider"}) {
				t.Fatalf("another provider changed: %v", got)
			}
		})
	}
}

const (
	openai    = schemas.OpenAI
	anthropic = schemas.Anthropic
)

func upsertFiltered(s *Store, p schemas.ModelProvider, keyID string, models []string) {
	s.Upsert(p, keyID, false, models, nil)
}

func upsertUnfiltered(s *Store, p schemas.ModelProvider, keyID string, models []string) {
	s.Upsert(p, keyID, true, models, nil)
}

func TestUpsertAndReadFiltered(t *testing.T) {
	s := newTestStore(t)
	upsertFiltered(s, openai, "k1", []string{"gpt-4o", "gpt-4o-mini"})

	got := s.ModelsForProvider(openai)
	want := []string{"gpt-4o", "gpt-4o-mini"}
	if !slices.Equal(got, want) {
		t.Fatalf("ModelsForProvider = %v, want %v", got, want)
	}
}

func TestFilteredAndUnfilteredDoNotMix(t *testing.T) {
	s := newTestStore(t)
	upsertFiltered(s, openai, "k1", []string{"gpt-4o"})
	upsertUnfiltered(s, openai, "k1", []string{"gpt-4o", "gpt-4o-mini", "o1"})

	if got := s.ModelsForProvider(openai); !slices.Equal(got, []string{"gpt-4o"}) {
		t.Errorf("filtered read = %v, want [gpt-4o]", got)
	}
	if got := s.UnfilteredModelsForProvider(openai); !slices.Equal(got, []string{"gpt-4o", "gpt-4o-mini", "o1"}) {
		t.Errorf("unfiltered read = %v, want [gpt-4o gpt-4o-mini o1]", got)
	}
}

func TestUnionAcrossKeys(t *testing.T) {
	s := newTestStore(t)
	upsertFiltered(s, openai, "k1", []string{"gpt-4o", "gpt-4o-mini"})
	upsertFiltered(s, openai, "k2", []string{"gpt-4o-mini", "o1"})

	got := s.ModelsForProvider(openai)
	want := []string{"gpt-4o", "gpt-4o-mini", "o1"}
	if !slices.Equal(got, want) {
		t.Fatalf("ModelsForProvider = %v, want %v", got, want)
	}
}

func TestInvalidateOneKeyPreservesOthers(t *testing.T) {
	s := newTestStore(t)
	upsertFiltered(s, openai, "k1", []string{"gpt-4o"})
	upsertFiltered(s, openai, "k2", []string{"o1"})
	upsertUnfiltered(s, openai, "k1", []string{"gpt-4o", "extra"})

	s.Invalidate(openai, "k1")

	if got := s.ModelsForProvider(openai); !slices.Equal(got, []string{"o1"}) {
		t.Errorf("after Invalidate, filtered = %v, want [o1]", got)
	}
	if got := s.UnfilteredModelsForProvider(openai); len(got) != 0 {
		t.Errorf("after Invalidate, unfiltered = %v, want empty (k1's unfiltered should also drop)", got)
	}
}

func TestInvalidateProviderDropsEverything(t *testing.T) {
	s := newTestStore(t)
	upsertFiltered(s, openai, "k1", []string{"gpt-4o"})
	upsertFiltered(s, openai, "k2", []string{"o1"})
	upsertFiltered(s, anthropic, "k3", []string{"claude-3-5-sonnet"})

	s.InvalidateProvider(openai)

	if got := s.ModelsForProvider(openai); len(got) != 0 {
		t.Errorf("openai after InvalidateProvider = %v, want empty", got)
	}
	if got := s.ModelsForProvider(anthropic); !slices.Equal(got, []string{"claude-3-5-sonnet"}) {
		t.Errorf("anthropic untouched = %v, want [claude-3-5-sonnet]", got)
	}
}

func TestRetainKeysDropsOnlyMissingKeys(t *testing.T) {
	s := newTestStore(t)
	upsertFiltered(s, openai, "k1", []string{"gpt-4o"})
	upsertUnfiltered(s, openai, "k1", []string{"gpt-4o", "gpt-4o-mini"})
	upsertFiltered(s, openai, "k2", []string{"o1"})
	upsertUnfiltered(s, openai, "k2", []string{"o1", "o1-mini"})
	upsertFiltered(s, openai, "k3", []string{"o3"})
	upsertFiltered(s, anthropic, "k9", []string{"claude-3-5-sonnet"})

	s.RetainKeys(openai, map[string]struct{}{"k1": {}, "k3": {}})

	// k2 is gone in both modes; k1 and k3 survive in both.
	if got := s.ModelsForProvider(openai); !slices.Equal(got, []string{"gpt-4o", "o3"}) {
		t.Errorf("filtered after RetainKeys = %v, want [gpt-4o o3]", got)
	}
	if got := s.UnfilteredModelsForProvider(openai); !slices.Equal(got, []string{"gpt-4o", "gpt-4o-mini"}) {
		t.Errorf("unfiltered after RetainKeys = %v, want [gpt-4o gpt-4o-mini]", got)
	}
	if got := s.ModelsForProvider(anthropic); !slices.Equal(got, []string{"claude-3-5-sonnet"}) {
		t.Errorf("other provider must be untouched, got %v", got)
	}
}

func TestRetainKeysEmptyKeepSetDropsAll(t *testing.T) {
	for _, tt := range []struct {
		name string
		keep map[string]struct{}
	}{
		{"nil keep set", nil},
		{"empty keep set", map[string]struct{}{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestStore(t)
			upsertFiltered(s, openai, "k1", []string{"gpt-4o"})
			upsertFiltered(s, anthropic, "k9", []string{"claude-3-5-sonnet"})

			s.RetainKeys(openai, tt.keep)

			if got := s.ModelsForProvider(openai); len(got) != 0 {
				t.Errorf("openai after empty RetainKeys = %v, want empty", got)
			}
			if got := s.ModelsForProvider(anthropic); !slices.Equal(got, []string{"claude-3-5-sonnet"}) {
				t.Errorf("other provider must be untouched, got %v", got)
			}
		})
	}
}

// TestRetainKeysKeylessSentinel pins the "" key ID (used by keyless providers
// such as Vertex and Bedrock) as an ordinary retainable member of the keep
// set, not a wildcard or an absent entry.
func TestRetainKeysKeylessSentinel(t *testing.T) {
	s := newTestStore(t)
	upsertFiltered(s, schemas.Vertex, "", []string{"gemini-2.0-flash"})
	upsertFiltered(s, schemas.Vertex, "stale-key", []string{"gemini-1.0-pro"})

	s.RetainKeys(schemas.Vertex, map[string]struct{}{"": {}})

	if got := s.ModelsForProvider(schemas.Vertex); !slices.Equal(got, []string{"gemini-2.0-flash"}) {
		t.Errorf("keyless retain = %v, want [gemini-2.0-flash]", got)
	}
}

// TestRetainKeysUnknownKeepEntriesAreHarmless covers the reload race where a
// key is in the config but was never successfully fetched: naming it in the
// keep set must not fabricate an entry or disturb the others.
func TestRetainKeysUnknownKeepEntriesAreHarmless(t *testing.T) {
	s := newTestStore(t)
	upsertFiltered(s, openai, "k1", []string{"gpt-4o"})

	s.RetainKeys(openai, map[string]struct{}{"k1": {}, "never-fetched": {}})

	if got := s.ModelsForProvider(openai); !slices.Equal(got, []string{"gpt-4o"}) {
		t.Errorf("after RetainKeys with unknown member = %v, want [gpt-4o]", got)
	}
	if n := len(s.Snapshot()); n != 1 {
		t.Errorf("Snapshot has %d entries, want 1 (no entry fabricated)", n)
	}
}

// TestRetainKeysIsRaceFreeUnderConcurrentAccess exercises RetainKeys against
// every other mutator and reader on the store at once. RetainKeys is the only
// method that both iterates the map and deletes from it, so it is the one most
// likely to be written without the write lock, and a map iteration racing a
// concurrent write is a runtime throw rather than a silent corruption. Run
// under -race to catch the unsynchronized case even when the scheduler happens
// not to interleave them.
func TestRetainKeysIsRaceFreeUnderConcurrentAccess(t *testing.T) {
	s := newTestStore(t)
	const goroutines = 8
	const iterations = 200

	providers := []schemas.ModelProvider{openai, anthropic}
	keyIDs := []string{"", "k1", "k2", "k3"}

	var wg sync.WaitGroup
	for g := range goroutines {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			p := providers[g%len(providers)]
			for i := range iterations {
				keyID := keyIDs[i%len(keyIDs)]
				switch g % 4 {
				case 0:
					s.Upsert(p, keyID, i%2 == 0, []string{"model-a", "model-b"}, nil)
				case 1:
					// Alternate the retained set so entries are constantly
					// being pruned and repopulated underneath the readers.
					keep := map[string]struct{}{keyID: {}}
					if i%3 == 0 {
						keep["k1"] = struct{}{}
					}
					s.RetainKeys(p, keep)
				case 2:
					_ = s.ModelsForProvider(p)
					_ = s.UnfilteredModelsForProvider(p)
				case 3:
					if i%5 == 0 {
						s.Invalidate(p, keyID)
					}
					_ = s.Snapshot()
				}
			}
		}(g)
	}
	wg.Wait()

	// Sanity check that the store is still coherent rather than merely
	// race-free: a final retain must leave a readable, well-formed view.
	s.Upsert(openai, "k1", false, []string{"model-a"}, nil)
	s.RetainKeys(openai, map[string]struct{}{"k1": {}})
	if got := s.ModelsForProvider(openai); !slices.Equal(got, []string{"model-a"}) {
		t.Fatalf("store incoherent after concurrent access: %v", got)
	}
}

// TestRetainKeysDoesNotRetainCallerMap pins the ownership half of the
// concurrency contract: the store must not hold a reference to the caller's
// keep map, or a caller reusing or mutating that map after the call would be
// racing the store's internals.
func TestRetainKeysDoesNotRetainCallerMap(t *testing.T) {
	s := newTestStore(t)
	upsertFiltered(s, openai, "k1", []string{"gpt-4o"})
	upsertFiltered(s, openai, "k2", []string{"o1"})

	keep := map[string]struct{}{"k1": {}}
	s.RetainKeys(openai, keep)

	// Mutating the caller's map afterwards must not retroactively change what
	// the store kept.
	keep["k2"] = struct{}{}
	delete(keep, "k1")

	if got := s.ModelsForProvider(openai); !slices.Equal(got, []string{"gpt-4o"}) {
		t.Fatalf("store observed post-call mutation of the keep map: %v, want [gpt-4o]", got)
	}
}

func TestKeylessProviderUsesEmptyKeyID(t *testing.T) {
	s := newTestStore(t)
	upsertFiltered(s, schemas.Vertex, "", []string{"gemini-2.0-flash"})

	if got := s.ModelsForProvider(schemas.Vertex); !slices.Equal(got, []string{"gemini-2.0-flash"}) {
		t.Errorf("keyless read = %v, want [gemini-2.0-flash]", got)
	}
}

func TestSnapshotIsDefensiveCopy(t *testing.T) {
	s := newTestStore(t)
	upsertFiltered(s, openai, "k1", []string{"gpt-4o"})

	snap := s.Snapshot()
	k := Key{Provider: openai, KeyID: "k1", Unfiltered: false}
	snap[k].Models[0] = "MUTATED"

	got := s.ModelsForProvider(openai)
	if !slices.Equal(got, []string{"gpt-4o"}) {
		t.Errorf("store mutated through Snapshot: %v", got)
	}
}

func TestUpsertCopiesInputSlice(t *testing.T) {
	s := newTestStore(t)
	input := []string{"gpt-4o"}
	s.Upsert(openai, "k1", false, input, nil)

	input[0] = "MUTATED"

	if got := s.ModelsForProvider(openai); !slices.Equal(got, []string{"gpt-4o"}) {
		t.Errorf("store mutated through input slice: %v", got)
	}
}

func TestModelsForProviderUnknownProviderReturnsEmpty(t *testing.T) {
	s := newTestStore(t)
	if got := s.ModelsForProvider(openai); len(got) != 0 {
		t.Errorf("unknown provider = %v, want empty", got)
	}
}

func TestUpsertOverwritesSameKey(t *testing.T) {
	s := newTestStore(t)
	upsertFiltered(s, openai, "k1", []string{"gpt-4o"})
	upsertFiltered(s, openai, "k1", []string{"o1"})

	if got := s.ModelsForProvider(openai); !slices.Equal(got, []string{"o1"}) {
		t.Errorf("after re-Upsert = %v, want [o1] (overwrite, not append)", got)
	}
}

// TestUpsertIfCurrentAcceptsUnchangedGeneration is the baseline: with nothing
// invalidating the provider in between, a guarded commit behaves exactly like
// a plain Upsert.
func TestUpsertIfCurrentAcceptsUnchangedGeneration(t *testing.T) {
	s := newTestStore(t)
	gen := s.Generation(openai)

	if !s.UpsertIfCurrent(openai, "k1", false, []string{"gpt-4o"}, nil, gen) {
		t.Fatal("UpsertIfCurrent reported a dropped write with no intervening invalidation")
	}
	if got := s.ModelsForProvider(openai); !slices.Equal(got, []string{"gpt-4o"}) {
		t.Errorf("after guarded upsert = %v, want [gpt-4o]", got)
	}
}

// TestUpsertIfCurrentDropsWriteAfterInvalidate is the core of the deleted-key
// fix. It reproduces the ordering a background refresh hits: read generation,
// start the (here, elided) upstream call, have the key deleted mid-flight, and
// only then try to commit. The commit must not resurrect the entry Invalidate
// just dropped, because nothing ever re-prunes a key that is no longer
// configured.
func TestUpsertIfCurrentDropsWriteAfterInvalidate(t *testing.T) {
	s := newTestStore(t)
	upsertFiltered(s, openai, "k1", []string{"gpt-4o"})

	gen := s.Generation(openai) // refresh pass starts here

	s.Invalidate(openai, "k1") // key deleted while the fetch is in flight

	if s.UpsertIfCurrent(openai, "k1", false, []string{"gpt-4o"}, nil, gen) {
		t.Fatal("UpsertIfCurrent committed a result fetched before the key was invalidated")
	}
	if got := s.ModelsForProvider(openai); len(got) != 0 {
		t.Errorf("after dropped commit = %v, want [] (deleted key must stay gone)", got)
	}
}

// TestInvalidateBumpsGenerationWithNoCachedEntry pins why the bump is
// unconditional. The dangerous case is precisely the one where Invalidate
// deletes nothing: the fetch it has to cancel has not written yet. Bumping only
// when an entry existed would leave that write unguarded.
func TestInvalidateBumpsGenerationWithNoCachedEntry(t *testing.T) {
	s := newTestStore(t)
	gen := s.Generation(openai)

	s.Invalidate(openai, "k1") // nothing cached for k1 yet

	if s.UpsertIfCurrent(openai, "k1", false, []string{"gpt-4o"}, nil, gen) {
		t.Fatal("UpsertIfCurrent committed after an Invalidate that happened to delete nothing")
	}
}

// TestInvalidateProviderAndRetainKeysBumpGeneration covers the other two
// invalidation entrypoints: provider delete and the pre-refetch prune both
// cancel in-flight fetches the same way Invalidate does.
func TestInvalidateProviderAndRetainKeysBumpGeneration(t *testing.T) {
	tests := []struct {
		name       string
		invalidate func(*Store)
	}{
		{"InvalidateProvider", func(s *Store) { s.InvalidateProvider(openai) }},
		{"RetainKeys", func(s *Store) { s.RetainKeys(openai, map[string]struct{}{"k2": {}}) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestStore(t)
			gen := s.Generation(openai)

			tt.invalidate(s)

			if s.UpsertIfCurrent(openai, "k1", false, []string{"gpt-4o"}, nil, gen) {
				t.Fatalf("UpsertIfCurrent committed a fetch that predates %s", tt.name)
			}
		})
	}
}

// TestGenerationIsPerProvider makes sure the counter does not couple unrelated
// providers: deleting a key on one must not throw away a healthy in-flight
// refresh for another. Providers refresh concurrently, so a shared counter
// would make every key edit anywhere cost a whole refresh cycle.
func TestGenerationIsPerProvider(t *testing.T) {
	s := newTestStore(t)
	gen := s.Generation(anthropic)

	s.Invalidate(openai, "k1")

	if !s.UpsertIfCurrent(anthropic, "k1", false, []string{"claude-sonnet"}, nil, gen) {
		t.Fatal("an OpenAI invalidation dropped an Anthropic commit")
	}
	if got := s.ModelsForProvider(anthropic); !slices.Equal(got, []string{"claude-sonnet"}) {
		t.Errorf("Anthropic after unrelated invalidation = %v, want [claude-sonnet]", got)
	}
}

// TestGenerationSurvivesProviderRemoval guards the decision not to prune the
// gen map. Resetting a removed provider's counter to 0 would make a fetch that
// captured 0 before the removal look current again once the provider was
// re-added, which is the exact write the guard exists to stop.
func TestGenerationSurvivesProviderRemoval(t *testing.T) {
	s := newTestStore(t)
	gen := s.Generation(openai) // fetch starts against the original provider

	s.InvalidateProvider(openai) // provider deleted...
	upsertFiltered(s, openai, "k1", []string{"o1"})
	s.InvalidateProvider(openai) // ...and re-added, then reloaded

	if s.UpsertIfCurrent(openai, "k1", false, []string{"gpt-4o"}, nil, gen) {
		t.Fatal("a pre-removal fetch committed after the provider was recreated")
	}
}

// TestUpsertIfCurrentCopiesInputSlice mirrors TestUpsertCopiesInputSlice: the
// guarded path must not retain the caller's backing array either.
func TestUpsertIfCurrentCopiesInputSlice(t *testing.T) {
	s := newTestStore(t)
	input := []string{"gpt-4o"}
	s.UpsertIfCurrent(openai, "k1", false, input, nil, s.Generation(openai))

	input[0] = "MUTATED"

	if got := s.ModelsForProvider(openai); !slices.Equal(got, []string{"gpt-4o"}) {
		t.Errorf("store mutated through input slice: %v", got)
	}
}

// TestConcurrentInvalidateAndGuardedUpsertAreRaceFree runs the guard under -race
// with invalidations and commits interleaving freely. The invariant is not which
// writes land but that the store stays consistent and no commit outlives the
// invalidation that followed its Generation read.
func TestConcurrentInvalidateAndGuardedUpsertAreRaceFree(t *testing.T) {
	s := newTestStore(t)
	const workers = 8
	const iterations = 100

	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for range iterations {
				gen := s.Generation(openai)
				if i%2 == 0 {
					s.Invalidate(openai, "k1")
					continue
				}
				s.UpsertIfCurrent(openai, "k1", false, []string{"gpt-4o"}, nil, gen)
				_ = s.ModelsForProvider(openai)
			}
		}(i)
	}
	wg.Wait()
}

// newTestStore returns a store over a new live store closed when the test ends.
func newTestStore(t testing.TB) *Store {
	t.Helper()
	live, err := livestore.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(live.Close)
	s, err := New(live, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// TestProvidersListsEachProviderOnce pins that Providers names every provider with an entry once,
// whatever keys and modes it has entries for, in sorted order.
func TestProvidersListsEachProviderOnce(t *testing.T) {
	s := newTestStore(t)
	upsertFiltered(s, openai, "k1", []string{"gpt-4o"})
	upsertUnfiltered(s, openai, "k1", []string{"gpt-4o"})
	upsertFiltered(s, openai, "k2", []string{"gpt-4o-mini"})
	upsertFiltered(s, anthropic, "k1", []string{"claude"})

	if got := s.Providers(); !slices.Equal(got, []schemas.ModelProvider{anthropic, openai}) {
		t.Fatalf("Providers() = %v, want [anthropic openai]", got)
	}
	s.InvalidateProvider(anthropic)
	if got := s.Providers(); !slices.Equal(got, []schemas.ModelProvider{openai}) {
		t.Fatalf("Providers() after invalidating anthropic = %v, want [openai]", got)
	}
}
