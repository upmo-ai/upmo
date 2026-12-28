package app

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestSearchDenseWorksWhenFTSEmpty(t *testing.T) {
	finder := &searchFinder{
		near: []Hit{{SourceID: sourceID, Seq: 0, Body: "paraphrase only"}},
	}
	embed := &scriptEmbed{model: "m", vector: hot(0)}
	got, err := Search(context.Background(), finder, embed, nil, allowAll, folderID, "tea")
	if err != nil {
		t.Fatal(err)
	}
	if embed.calls != 1 || finder.nearCalls != 1 {
		t.Fatalf("embed=%d near=%d", embed.calls, finder.nearCalls)
	}
	if len(got) != 1 || got[0].Body != "paraphrase only" {
		t.Fatalf("hits = %+v", got)
	}
}

func TestSearchEmptyWhenBothListsEmpty(t *testing.T) {
	finder := &searchFinder{}
	embed := &scriptEmbed{model: "m", vector: hot(0)}
	got, err := Search(context.Background(), finder, embed, nil, allowAll, folderID, "tea")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("hits=%d", len(got))
	}
}

func TestSearchFTSOrderWithoutEmbedder(t *testing.T) {
	finder := &searchFinder{lexical: []Hit{
		{SourceID: sourceID, Seq: 0, Body: "first"},
		{SourceID: sourceID, Seq: 1, Body: "second"},
	}}
	got, err := Search(context.Background(), finder, nil, nil, allowAll, folderID, "tea")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Body != "first" || got[1].Body != "second" {
		t.Fatalf("hits = %+v", got)
	}
	if finder.nearCalls != 0 {
		t.Fatalf("near calls = %d", finder.nearCalls)
	}
}

func TestSearchDenseAddsParaphraseMissedByFTS(t *testing.T) {
	other := "018f3b2c-7a10-7c4a-8e11-dddddddddddd"
	finder := &searchFinder{
		lexical: []Hit{{SourceID: sourceID, Seq: 0, Body: "exact token tea"}},
		near:    []Hit{{SourceID: other, Seq: 0, Body: "a warm infusion she likes"}},
	}
	embed := &scriptEmbed{model: "m", vector: hot(0)}
	got, err := Search(context.Background(), finder, embed, nil, allowAll, folderID, "oolong brew")
	if err != nil {
		t.Fatal(err)
	}
	if finder.nearCalls != 1 {
		t.Fatalf("near calls = %d", finder.nearCalls)
	}
	found := false
	for _, hit := range got {
		if hit.SourceID == other && hit.Body == "a warm infusion she likes" {
			found = true
		}
	}
	if !found {
		t.Fatalf("dense-only hit missing: %+v", got)
	}
}

func TestSearchRerankerCannotInventIDs(t *testing.T) {
	finder := &searchFinder{lexical: []Hit{
		{SourceID: sourceID, Seq: 0, Body: "first"},
		{SourceID: sourceID, Seq: 1, Body: "second"},
	}}
	got, err := Search(context.Background(), finder, nil, inventedReranker{}, allowAll, folderID, "tea")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Body != "first" || got[1].Body != "second" {
		t.Fatalf("hits = %+v", got)
	}
}

func TestSearchRejectsABlankQuery(t *testing.T) {
	finder := &searchFinder{}
	_, err := Search(context.Background(), finder, nil, nil, allowAll, folderID, "  ")
	if err == nil || finder.lexicalCalls != 0 {
		t.Fatalf("err=%v calls=%d", err, finder.lexicalCalls)
	}
}

func TestSearchPreservesCuratedAndWebProvenance(t *testing.T) {
	other := "018f3b2c-7a10-7c4a-8e11-dddddddddddd"
	finder := &searchFinder{
		lexical: []Hit{
			{SourceID: sourceID, Seq: 0, Body: "curated guide", Provenance: ProvenanceCurated},
			{SourceID: other, Seq: 0, Body: "web clip", Provenance: ProvenanceWeb},
		},
	}
	got, err := Search(context.Background(), finder, nil, nil, allowAll, folderID, "guide")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("hits = %+v", got)
	}
	if got[0].Provenance != ProvenanceCurated || got[0].Provenance.Untrusted() {
		t.Fatalf("curated hit = %+v", got[0])
	}
	if got[1].Provenance != ProvenanceWeb || !got[1].Provenance.Untrusted() {
		t.Fatalf("web hit = %+v", got[1])
	}
}

func TestSearchTreatsEmptyProvenanceAsUntrusted(t *testing.T) {
	if !Provenance("").Untrusted() {
		t.Fatal("empty provenance must fail closed as untrusted")
	}
	finder := &searchFinder{
		lexical: []Hit{{SourceID: sourceID, Seq: 0, Body: "unknown origin", Provenance: ""}},
	}
	got, err := Search(context.Background(), finder, nil, nil, allowAll, folderID, "origin")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !got[0].Provenance.Untrusted() {
		t.Fatalf("expected empty provenance hit to stay untrusted, got %+v", got)
	}
}

// UPM-565 6.b: Search filters dense hits by the question embed's model,
// rather than rereading the workspace setting after a switch.
func TestSearchCrossesReindex(t *testing.T) {
	finder := &searchFinder{lexical: []Hit{{SourceID: sourceID, Body: "text hit"}}}
	got, err := Search(context.Background(), finder, &scriptEmbed{model: "model-old", vector: hot(0)}, nil, allowAll, folderID, "text")
	if err != nil {
		t.Fatal(err)
	}
	if finder.model != "model-old" || len(got) != 1 || got[0].Body != "text hit" {
		t.Fatalf("model=%q hits=%+v, want model-old and text hit", finder.model, got)
	}
}

const (
	folderA = "018f3b2c-7a10-7c4a-8e11-0000000000aa"
	folderB = "018f3b2c-7a10-7c4a-8e11-0000000000bb"
	folderX = "018f3b2c-7a10-7c4a-8e11-0000000000cc"
)

// hitsOf returns one curated hit per body length, in seq order.
func hitsOf(sizes ...int) []Hit {
	hits := make([]Hit, len(sizes))
	for i, size := range sizes {
		hits[i] = Hit{SourceID: sourceID, Revision: 1, Seq: i, Body: strings.Repeat("x", size), Provenance: ProvenanceCurated}
	}
	return hits
}

func seqs(hits []Hit) []int {
	out := make([]int, len(hits))
	for i, hit := range hits {
		out[i] = hit.Seq
	}
	return out
}

// UPM-328 4.a, 4.b, 4.c: whole chunks, at most eight, within 2,000 tokens. A
// first chunk over the budget stands alone.
func TestSearchFoldersPacksWholeChunks(t *testing.T) {
	for _, tc := range []struct {
		name  string
		sizes []int
		want  []int
	}{
		{"2,000 tokens hold four", []int{2000, 2000, 2000, 2000, 2000, 2000}, []int{2000, 2000, 2000, 2000}},
		{"at most eight", []int{40, 40, 40, 40, 40, 40, 40, 40, 40, 40}, []int{40, 40, 40, 40, 40, 40, 40, 40}},
		{"one large chunk stands alone", []int{9000, 40}, []int{9000}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := SearchFolders(context.Background(), &searchFinder{lexical: hitsOf(tc.sizes...)}, nil, nil, allowAll, SearchRequest{Query: "tea"})
			if err != nil {
				t.Fatal(err)
			}
			sizes := make([]int, len(got.Hits))
			for i, hit := range got.Hits {
				sizes[i] = len(hit.Body)
			}
			if !reflect.DeepEqual(sizes, tc.want) {
				t.Fatalf("body sizes = %v, want %v", sizes, tc.want)
			}
		})
	}
}

// UPM-328 4.d.
func TestHitID(t *testing.T) {
	if got, want := (Hit{SourceID: sourceID, Revision: 3, Seq: 7}).ID(), sourceID+":3:7"; got != want {
		t.Fatalf("ID() = %q, want %q", got, want)
	}
}

// UPM-328 4.e.
func TestSearchFoldersSaysNothingFound(t *testing.T) {
	embed := &scriptEmbed{model: "m", vector: hot(0)}
	got, err := SearchFolders(context.Background(), &searchFinder{}, embed, nil, allowAll, SearchRequest{Query: "tea"})
	if err != nil {
		t.Fatal(err)
	}
	want := SearchResult{Hits: []Hit{}, Unranked: true, Message: "No passage in knowledge answers this"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("no match = %#v, want %#v", got, want)
	}
	got, err = SearchFolders(context.Background(), &searchFinder{lexical: hitsOf(3)}, embed, nil, allowAll, SearchRequest{Query: "tea"})
	if err != nil {
		t.Fatal(err)
	}
	if want := (SearchResult{Hits: hitsOf(3), Unranked: true}); !reflect.DeepEqual(got, want) {
		t.Fatalf("one match = %#v, want %#v", got, want)
	}
}

// UPM-328 4.f.
func TestSearchFoldersMarksUnranked(t *testing.T) {
	for _, tc := range []struct {
		name     string
		reranker Reranker
		order    []int
		unranked bool
	}{
		{"reversed", rerankFunc(func(hits []Hit) ([]Hit, error) { return []Hit{hits[1], hits[0]}, nil }), []int{1, 0}, false},
		{"failed", rerankFunc(func([]Hit) ([]Hit, error) { return nil, errors.New("ranker down") }), []int{0, 1}, true},
		{"invented ids", inventedReranker{}, []int{0, 1}, true},
		{"none", nil, []int{0, 1}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := SearchFolders(context.Background(), &searchFinder{lexical: hitsOf(3, 3)}, nil, tc.reranker, allowAll, SearchRequest{Query: "tea"})
			if err != nil {
				t.Fatal(err)
			}
			if order := seqs(got.Hits); !reflect.DeepEqual(order, tc.order) || got.Unranked != tc.unranked {
				t.Fatalf("order=%v unranked=%t, want %v %t", order, got.Unranked, tc.order, tc.unranked)
			}
		})
	}
}

// UPM-328 4.g.
func TestSearchFoldersEmbedsOnce(t *testing.T) {
	finder := &searchFinder{lexical: hitsOf(3)}
	embed := &scriptEmbed{model: "m", vector: hot(0)}
	req := SearchRequest{Query: "tea", Scope: Scope{Folders: []string{folderA, folderB, folderX}}}
	if _, err := SearchFolders(context.Background(), finder, embed, nil, allowAll, req); err != nil {
		t.Fatal(err)
	}
	if embed.calls != 1 || finder.nearCalls != 1 || finder.lexicalCalls != 1 {
		t.Fatalf("embed=%d near=%d lexical=%d, want 1 of each", embed.calls, finder.nearCalls, finder.lexicalCalls)
	}
	if !reflect.DeepEqual(finder.scopes, []Scope{req.Scope, req.Scope}) {
		t.Fatalf("scopes = %v, want the request's scope twice", finder.scopes)
	}
}

// UPM-328 4.h: a refused role is an error; any other vector failure leaves the
// full-text hits.
func TestSearchFoldersNearErrors(t *testing.T) {
	embed := &scriptEmbed{model: "m", vector: hot(0)}
	if _, err := SearchFolders(context.Background(), &searchFinder{lexical: hitsOf(3), nearErr: ErrAccess}, embed, nil, allowAll, SearchRequest{Query: "tea"}); !errors.Is(err, ErrAccess) {
		t.Fatalf("refused near = %v, want ErrAccess", err)
	}
	got, err := SearchFolders(context.Background(), &searchFinder{lexical: hitsOf(3), nearErr: errors.New("near failed")}, embed, nil, allowAll, SearchRequest{Query: "tea"})
	if err != nil || !reflect.DeepEqual(got.Hits, hitsOf(3)) {
		t.Fatalf("failed near = %+v %v, want the full-text hit", got.Hits, err)
	}
}

// UPM-328 4.j: a reingest between the two queries cannot merge two revisions.
func TestSearchFoldersKeepsRevisionsApart(t *testing.T) {
	finder := &searchFinder{
		lexical: []Hit{{SourceID: sourceID, Revision: 1, Seq: 0, Body: "old"}},
		near:    []Hit{{SourceID: sourceID, Revision: 2, Seq: 0, Body: "new"}},
	}
	got, err := SearchFolders(context.Background(), finder, &scriptEmbed{model: "m", vector: hot(0)}, nil, allowAll, SearchRequest{Query: "tea"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Hits) != 2 {
		t.Fatalf("hits = %+v, want both revisions", got.Hits)
	}
}

// UPM-328 6.a: the caller's folders and the agent's folders only narrow.
func TestNewSearchRequestNarrowsFolders(t *testing.T) {
	for _, tc := range []struct {
		name            string
		folders, agents []string
		want            []string
	}{
		{"neither", nil, nil, nil},
		{"empty caller list", []string{}, nil, nil},
		{"caller only", []string{folderA}, nil, []string{folderA}},
		{"hidden folder", []string{folderX}, nil, []string{folderX}},
		{"agent only", nil, []string{folderA}, []string{folderA}},
		{"agent and empty caller list", []string{}, []string{folderA}, []string{folderA}},
		{"overlap", []string{folderA, folderB}, []string{folderA}, []string{folderA}},
		{"no overlap", []string{folderB}, []string{folderA}, []string{}},
		{"hidden agent folder", nil, []string{folderX}, []string{folderX}},
		{"uppercase caller id", []string{strings.ToUpper(folderA)}, []string{folderA}, []string{folderA}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NewSearchRequest("tea", tc.folders, tc.agents, "", " ")
			if err != nil {
				t.Fatal(err)
			}
			// DeepEqual tells the nil "no filter" from the empty "nothing".
			if want := (SearchRequest{Query: "tea", Scope: Scope{Folders: tc.want}}); !reflect.DeepEqual(got, want) {
				t.Fatalf("request = %#v, want %#v", got, want)
			}
		})
	}
	for _, bad := range [][2][]string{{{"nope"}, nil}, {{folderA, ""}, nil}, {nil, {"nope"}}} {
		if _, err := NewSearchRequest("tea", bad[0], bad[1], "", ""); !errors.Is(err, ErrFolder) {
			t.Fatalf("folders %q agent %q = %v, want ErrFolder", bad[0], bad[1], err)
		}
	}
}

func TestNewSearchRequestParsesDates(t *testing.T) {
	at := func(raw string) *time.Time {
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			t.Fatal(err)
		}
		return &parsed
	}
	for _, tc := range []struct {
		name, from, to   string
		wantFrom, wantTo *time.Time
	}{
		{"one day", "2026-12-25", "2026-12-25", at("2026-12-25T00:00:00Z"), at("2026-12-25T23:59:59.999999Z")},
		{"instants", "2026-12-25T10:00:00+02:00", "2026-12-25T08:00:00Z", at("2026-12-25T08:00:00Z"), at("2026-12-25T08:00:00Z")},
		{"from only", " 2026-12-26 ", "", at("2026-12-26T00:00:00Z"), nil},
		{"to only", "", "2026-12-31", nil, at("2026-12-31T23:59:59.999999Z")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NewSearchRequest("tea", nil, nil, tc.from, tc.to)
			if err != nil {
				t.Fatal(err)
			}
			same := func(a, b *time.Time) bool { return (a == nil) == (b == nil) && (a == nil || a.Equal(*b)) }
			if !same(got.From, tc.wantFrom) || !same(got.To, tc.wantTo) {
				t.Fatalf("range = %v to %v, want %v to %v", got.From, got.To, tc.wantFrom, tc.wantTo)
			}
		})
	}
	for _, bad := range [][2]string{{"25-12-2026", ""}, {"", "tomorrow"}, {"2026-12-26", "2026-12-25"}} {
		if _, err := NewSearchRequest("tea", nil, nil, bad[0], bad[1]); !errors.Is(err, ErrDates) {
			t.Fatalf("from %q to %q = %v, want ErrDates", bad[0], bad[1], err)
		}
	}
}

// UPM-328 6.b: an empty folder list is nothing, not everything.
func TestSearchFoldersNeverWidensAnEmptyScope(t *testing.T) {
	finder := &searchFinder{lexical: hitsOf(3), near: hitsOf(3)}
	embed := &scriptEmbed{model: "m", vector: hot(0)}
	got, err := SearchFolders(context.Background(), finder, embed, nil, allowAll, SearchRequest{Query: "tea", Scope: Scope{Folders: []string{}}})
	if err != nil {
		t.Fatal(err)
	}
	if want := (SearchResult{Hits: []Hit{}, Unranked: true, Message: NothingFound}); !reflect.DeepEqual(got, want) {
		t.Fatalf("empty scope = %#v, want %#v", got, want)
	}
	if finder.lexicalCalls != 0 || finder.nearCalls != 0 || embed.calls != 0 {
		t.Fatalf("lexical=%d near=%d embed=%d, want no call", finder.lexicalCalls, finder.nearCalls, embed.calls)
	}
}

type searchFinder struct {
	lexicalCalls int
	nearCalls    int
	model        string
	scopes       []Scope
	nearErr      error
	lexical      []Hit
	near         []Hit
}

func (f *searchFinder) Lexical(_ context.Context, _ Access, scope Scope, _ string, _ int) ([]Hit, error) {
	f.lexicalCalls++
	f.scopes = append(f.scopes, scope)
	return f.lexical, nil
}

func (f *searchFinder) Near(_ context.Context, _ Access, scope Scope, model string, _ []float32, _ int) ([]Hit, error) {
	f.nearCalls++
	f.model = model
	f.scopes = append(f.scopes, scope)
	return f.near, f.nearErr
}

type inventedReranker struct{}

func (inventedReranker) Rerank(context.Context, string, []Hit) ([]Hit, error) {
	return []Hit{{SourceID: "nope", Seq: 9, Body: "invented"}}, nil
}

type rerankFunc func([]Hit) ([]Hit, error)

func (f rerankFunc) Rerank(_ context.Context, _ string, hits []Hit) ([]Hit, error) { return f(hits) }
