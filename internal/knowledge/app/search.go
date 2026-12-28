package app

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/upmo-ai/upmo/internal/knowledge/domain"
	"github.com/upmo-ai/upmo/internal/platform/retrieval"
)

const (
	// LexicalCandidates is the FTS body match list. A prefix match alone is not on it.
	LexicalCandidates = 50
	// DenseCandidates is the halfvec neighbor list when embeddings exist.
	DenseCandidates = 50
	// SearchLimit is how many fused hits a call returns after optional rerank.
	SearchLimit = 8
	// SearchTokens bounds the bodies of one search, in estimated tokens.
	SearchTokens = 2000
	// RRFK is the reciprocal rank fusion constant (same as memory).
	RRFK = 60
)

// Provenance identifies whether a source chunk came from curated workspace
// material or an untrusted web-fetched source.
type Provenance string

const (
	ProvenanceCurated Provenance = "curated"
	ProvenanceWeb     Provenance = "web"
)

// Untrusted reports whether content with this provenance must be treated as
// untrusted input by the write guard. Unknown or empty provenance fails closed.
func (p Provenance) Untrusted() bool {
	return p != ProvenanceCurated
}

// NothingFound is the message of a search with no word match and no vector match.
const NothingFound = "No passage in knowledge answers this"

// Hit is evidence: the verbatim chunk with what a reader needs to cite it.
// The ranking prefix is not included.
type Hit struct {
	SourceID   string
	Revision   int
	Seq        int
	Title      string
	FolderID   string
	FolderName string
	// UpdatedAt is the source's last update, RFC 3339 in UTC, whole seconds.
	UpdatedAt  string
	Body       string
	Provenance Provenance
}

// ID is the citation id of the chunk: "<source_id>:<revision>:<seq>".
func (h Hit) ID() string {
	return h.SourceID + ":" + strconv.Itoa(h.Revision) + ":" + strconv.Itoa(h.Seq)
}

// Scope narrows a search below what row security shows. Nil Folders is every
// folder the person may view; an empty non-nil list is none.
type Scope struct {
	Folders []string
	// From and To bound the source's last update. Both ends count.
	From, To *time.Time
}

// SearchRequest is one search across folders. NewSearchRequest builds it from
// caller text.
type SearchRequest struct {
	Query string
	Scope
}

// SearchResult is what a search found. Hits is never nil. Unranked means no
// reranker ordered the hits. Message is NothingFound when nothing matched.
type SearchResult struct {
	Hits     []Hit
	Unranked bool
	Message  string
}

// Finder runs scoped lexical and dense queries. The scope is applied before
// each limit.
type Finder interface {
	Lexical(ctx context.Context, access Access, scope Scope, query string, limit int) ([]Hit, error)
	Near(ctx context.Context, access Access, scope Scope, model string, vector []float32, limit int) ([]Hit, error)
}

// Reranker reorders fused hits. It cannot add a chunk absent from the fused set.
type Reranker interface {
	Rerank(ctx context.Context, query string, hits []Hit) ([]Hit, error)
}

// NewSearchRequest turns caller text into a request. folders is what the
// caller asked for and allowed is the agent's list; an empty list on either
// side does not filter. When both are set only their overlap is searched, and
// no overlap is an empty list, which finds nothing. Dates are YYYY-MM-DD days
// in UTC or RFC 3339 instants, and blank means absent.
func NewSearchRequest(query string, folders, allowed []string, from, to string) (SearchRequest, error) {
	asked, err := folderIDs(folders)
	if err != nil {
		return SearchRequest{}, err
	}
	scope, err := folderIDs(allowed)
	if err != nil {
		return SearchRequest{}, err
	}
	switch {
	case scope == nil:
		scope = asked
	case asked != nil:
		scope = slices.DeleteFunc(scope, func(id string) bool { return !slices.Contains(asked, id) })
	}
	start, _, err := searchDate(from)
	if err != nil {
		return SearchRequest{}, err
	}
	_, end, err := searchDate(to)
	if err != nil {
		return SearchRequest{}, err
	}
	if start != nil && end != nil && start.After(*end) {
		return SearchRequest{}, ErrDates
	}
	return SearchRequest{Query: query, Scope: Scope{Folders: scope, From: start, To: end}}, nil
}

// folderIDs rewrites ids in canonical form. An empty list is nil.
func folderIDs(raw []string) ([]string, error) {
	var ids []string
	for _, id := range raw {
		parsed, err := uuid.Parse(id)
		if err != nil {
			return nil, ErrFolder
		}
		ids = append(ids, parsed.String())
	}
	return ids, nil
}

// searchDate is the first and last moment raw names: a whole UTC day at the
// microsecond Postgres keeps, or one instant twice. Blank is nil.
func searchDate(raw string) (first, last *time.Time, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil, nil
	}
	if day, err := time.Parse(time.DateOnly, raw); err == nil {
		end := day.AddDate(0, 0, 1).Add(-time.Microsecond)
		return &day, &end, nil
	}
	at, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return nil, nil, ErrDates
	}
	return &at, &at, nil
}

// Search returns verbatim chunks from one folder. It is SearchFolders with
// that folder as the scope.
func Search(
	ctx context.Context,
	finder Finder,
	embedder Embedder,
	reranker Reranker,
	access Access,
	folderID, query string,
) ([]Hit, error) {
	found, err := SearchFolders(ctx, finder, embedder, reranker, access,
		SearchRequest{Query: query, Scope: Scope{Folders: []string{folderID}}})
	return found.Hits, err
}

// SearchFolders returns verbatim chunks from the folders in the request that
// row security lets the person view. FTS and halfvec lists are fused with
// reciprocal rank fusion when an embedder answers; otherwise FTS order stands.
// A nil or failing reranker leaves the fused order. The result holds at most
// SearchLimit whole chunks within SearchTokens; a larger first chunk stands alone.
func SearchFolders(
	ctx context.Context,
	finder Finder,
	embedder Embedder,
	reranker Reranker,
	access Access,
	req SearchRequest,
) (SearchResult, error) {
	if err := checkAccess(access); err != nil {
		return SearchResult{}, err
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		return SearchResult{}, ErrQuery
	}
	if _, err := folderIDs(req.Folders); err != nil {
		return SearchResult{}, err
	}
	nothing := SearchResult{Hits: []Hit{}, Unranked: true, Message: NothingFound}
	if finder == nil || (req.Folders != nil && len(req.Folders) == 0) {
		return nothing, nil
	}
	lexical, err := finder.Lexical(ctx, access, req.Scope, query, LexicalCandidates)
	if err != nil {
		return SearchResult{}, err
	}
	dense, err := near(ctx, finder, embedder, access, req.Scope, query)
	if err != nil {
		return SearchResult{}, err
	}
	fused := retrieval.Fuse([][]Hit{lexical, dense}, hitKey, hitLess, mergeLexical, RRFK, LexicalCandidates)
	if len(fused) == 0 {
		return nothing, nil
	}
	var rank func(context.Context, string, []Hit) ([]Hit, error)
	if reranker != nil {
		rank = reranker.Rerank
	}
	hits, ranked := retrieval.Rerank(ctx, query, fused, hitKey, rank)
	hits = hits[:min(len(hits), SearchLimit)]
	packed := retrieval.Pack(hits, SearchTokens, func(hit Hit) int { return domain.EstTokens(hit.Body) })
	if len(packed) == 0 {
		packed = hits[:1]
	}
	return SearchResult{Hits: packed, Unranked: !ranked}, nil
}

// near embeds the query once and returns the closest chunks. Without a usable
// vector the search is full text only; only a refused role is an error.
func near(
	ctx context.Context,
	finder Finder,
	embedder Embedder,
	access Access,
	scope Scope,
	query string,
) ([]Hit, error) {
	if embedder == nil {
		return nil, nil
	}
	model, vectors, err := embedder.Embed(ctx, []string{query})
	if err != nil || len(vectors) != 1 || domain.VectorOK(vectors[0]) != nil {
		return nil, nil
	}
	hits, err := finder.Near(ctx, access, scope, model, vectors[0], DenseCandidates)
	if errors.Is(err, ErrAccess) {
		return nil, err
	}
	if err != nil {
		return nil, nil
	}
	return hits, nil
}

// hitID holds the revision because the two lists come from two transactions,
// and a reingest can fall between them.
type hitID struct {
	sourceID      string
	revision, seq int
}

func hitKey(hit Hit) hitID {
	return hitID{sourceID: hit.SourceID, revision: hit.Revision, seq: hit.Seq}
}

func hitLess(a, b Hit) bool {
	if a.SourceID != b.SourceID {
		return a.SourceID < b.SourceID
	}
	if a.Revision != b.Revision {
		return a.Revision < b.Revision
	}
	return a.Seq < b.Seq
}

func mergeLexical(a, b Hit) Hit {
	if b.Provenance.Untrusted() {
		a.Provenance = b.Provenance
	}
	return a
}
