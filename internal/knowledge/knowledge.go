// Package knowledge is the knowledge context. It embeds this context's SQL.
// A folder is the access scope. A source is the store of record.
package knowledge

import (
	"embed"
	"io/fs"

	"context"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/upmo-ai/upmo/internal/knowledge/adapters/blob"
	"github.com/upmo-ai/upmo/internal/knowledge/adapters/convert"
	"github.com/upmo-ai/upmo/internal/knowledge/adapters/fetch"
	"github.com/upmo-ai/upmo/internal/knowledge/adapters/gateway"
	httpapi "github.com/upmo-ai/upmo/internal/knowledge/adapters/http"
	"github.com/upmo-ai/upmo/internal/knowledge/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/knowledge/app"
	"github.com/upmo-ai/upmo/internal/knowledge/domain"
	"github.com/upmo-ai/upmo/internal/platform/jobs"
)

// Schema is the Postgres schema this context owns.
const Schema = "knowledge"

//go:embed migrations/*.sql
var migrations embed.FS

// Migrations returns this context's migration files. A runner applies them
// and nothing from any other context.
func Migrations() fs.FS {
	files, err := fs.Sub(migrations, "migrations")
	if err != nil {
		panic("knowledge: embed migrations: " + err.Error())
	}
	return files
}

// Handler serves folders and sources to a signed-in person. Access is who
// asks, and Store keeps folders and sources in the knowledge schema.
type (
	Handler    = httpapi.Handler
	Access     = app.Access
	Store      = postgres.Store
	Embedder   = app.Embedder
	Finder     = app.Finder
	Hit        = app.Hit
	Provenance = app.Provenance
	// Scope, SearchRequest and SearchResult are the search across folders.
	Scope         = app.Scope
	SearchRequest = app.SearchRequest
	SearchResult  = app.SearchResult
	// ShareGrants is the identity side of a folder share; brain joins it.
	ShareGrants = app.ShareGrants
	ShareMember = app.ShareMember
	ShareGrant  = domain.ShareGrant
	// EnrichChunk is the chunk an enrichment write names.
	EnrichChunk = app.EnrichChunk
	// EnrichDeps and EnrichModel are what the enrichment job needs.
	EnrichDeps  = app.EnrichDeps
	EnrichModel = app.EnrichModel
)

const (
	ProvenanceCurated = app.ProvenanceCurated
	ProvenanceWeb     = app.ProvenanceWeb

	// EnrichQueue, EnrichWorkers and EnrichSlice set up the enrichment job.
	EnrichQueue   = app.EnrichQueue
	EnrichWorkers = app.EnrichWorkers
	EnrichSlice   = app.EnrichSlice
)

// Adapters for URL and file ingest: the body converter with its optional
// sidecar, the URL fetcher, the original upload volume and the gateway
// embed client.
type (
	Converter       = convert.Client
	Sidecar         = convert.Sidecar
	PassThroughText = app.PassThroughText
	Fetcher         = fetch.HTTPFetcher
	Volume          = blob.Volume
	EmbedClient     = gateway.Client
	EmbedError      = gateway.HTTPError
)

// NewStore returns the knowledge Store on pool. A nil enqueuer enqueues no jobs.
func NewStore(pool *pgxpool.Pool, enqueuer jobs.Enqueuer) Store {
	return postgres.Store{Pool: pool, Enqueuer: enqueuer}
}

// AddEnrichWorker registers the job that writes search context for chunks.
func AddEnrichWorker(workers *river.Workers, deps EnrichDeps) { app.AddEnrichWorker(workers, deps) }

// NewFetcher returns the URL fetcher for URL ingest.
func NewFetcher() Fetcher { return fetch.New() }

// OpenSidecar returns the conversion sidecar at baseURL, its calls signed
// with the markitdown key. development and caFile (UPMO_TLS_CA_FILE) decide
// the TLS the sidecar must offer.
func OpenSidecar(baseURL, markitdownKey string, development bool, caFile string) (*Sidecar, error) {
	return convert.OpenSidecar(baseURL, markitdownKey, development, caFile)
}

// OpenEmbedder returns a client that embeds with the workspace embedding model,
// signed with the gateway key. development and caFile (UPMO_TLS_CA_FILE) decide the TLS the
// gateway must offer.
func OpenEmbedder(baseURL, serviceKey string, development bool, caFile string) (EmbedClient, error) {
	return gateway.Open(baseURL, serviceKey, development, caFile)
}

// Search returns the hits for query in one folder.
func Search(ctx context.Context, finder Finder, embedder Embedder, reranker app.Reranker, access Access, folderID, query string) ([]Hit, error) {
	return app.Search(ctx, finder, embedder, reranker, access, folderID, query)
}

// NewSearchRequest parses a caller's folders and dates into a request that
// stays inside the allowed folders. No allowed folder means no limit.
func NewSearchRequest(query string, folders, allowed []string, from, to string) (SearchRequest, error) {
	return app.NewSearchRequest(query, folders, allowed, from, to)
}

// SearchFolders returns the hits for a request across the folders access may view.
func SearchFolders(ctx context.Context, finder Finder, embedder Embedder, reranker app.Reranker, access Access, req SearchRequest) (SearchResult, error) {
	return app.SearchFolders(ctx, finder, embedder, reranker, access, req)
}

// EmbedText is the exact text a stored chunk sends to the embedding model.
func EmbedText(prefix, body string) string { return app.EmbedText(prefix, body) }

// VectorOK refuses a vector that a chunk cannot store.
func VectorOK(v []float32) error { return domain.VectorOK(v) }
