package app

import (
	"context"
	"crypto/sha256"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/upmo-ai/upmo/internal/knowledge/domain"
	"github.com/upmo-ai/upmo/internal/platform/trustfence"
)

const (
	prefixBytes    = 200 * domain.TokenBytes
	EmbeddingBatch = 64
)

var (
	// ErrTitle is a source with no title.
	ErrTitle = errors.New("knowledge: source needs a title")
	// ErrName is a folder with no name.
	ErrName = errors.New("knowledge: folder needs a name")
	// ErrAccess is a missing person or an empty allow list.
	ErrAccess = errors.New("knowledge: access")
	// ErrGone is a folder the person cannot see.
	ErrGone = errors.New("knowledge: gone")
	// ErrFolder is a folder id that is not a UUID, or a source in another folder.
	ErrFolder = errors.New("knowledge: folder")
	// ErrQuery is a blank search query.
	ErrQuery = errors.New("knowledge: query")
	// ErrDates is a search date that does not parse, or a range that runs backwards.
	ErrDates = errors.New("knowledge: dates must be YYYY-MM-DD or RFC 3339, with from before to")
	// ErrBody is a source body that is not valid UTF-8.
	ErrBody = errors.New("knowledge: body")
	// ErrNoEmbeddingModel leaves chunks stored for full-text search.
	ErrNoEmbeddingModel = errors.New("knowledge: no embedding model")
)

// Access is the person and the allow list for this transaction.
// The database still decides what those permissions can see.
// Teams, SharedView and SharedEdit are uuid array literals; empty is "{}".
type Access struct {
	UserID     string
	Allow      string
	Teams      string
	SharedView string
	SharedEdit string
}

// Draft is one source to store. Body is kept verbatim.
// Kind, SourceRef and Provenance apply on insert; empty Kind is markdown.
// Reingest ends an unchanged source ready; any other save of it is a no-op.
type Draft struct {
	FolderID   string
	SourceID   string
	Title      string
	Body       string
	Kind       string
	SourceRef  string
	Provenance string
	Reingest   bool
	// shortcut: xmin can repeat on this row after about 4 billion transactions. Use a wider version if runs can last that long.
	Version string
}

// Result is what an ingest did. Skipped means the stored hash already matched.
// Status is the one it left; it is empty when it did not touch the source.
type Result struct {
	ID       string
	Revision int
	Chunks   int
	Skipped  bool
	Status   string
}

// Summarizer proposes a ranking prefix for one chunk. The prefix is not evidence.
type Summarizer interface {
	Prefix(ctx context.Context, body string) (string, error)
}

// Embedder embeds prefix and body. It does not see the title.
type Embedder interface {
	Embed(ctx context.Context, texts []string) (model string, vectors [][]float32, err error)
}

// Current is the published source, when there is one.
type Current struct {
	Version  string
	Found    bool
	ID       string
	Revision int
	Hash     [32]byte
}

// Piece is one verbatim chunk, its heading path metadata, the source
// language configuration and its quarantined prefix.
type Piece struct {
	Body        string
	HeadingPath string
	Language    string
	Prefix      string
	Vector      []float32
	Model       string
}

// Tx is one ingest transaction.
type Tx interface {
	Current(ctx context.Context, folderID, sourceID string) (Current, error)
	// Resume makes an unchanged source ready. ErrReingest means the source is
	// no longer the one Current read.
	Resume(ctx context.Context, folderID string, current Current) (status string, err error)
	Save(ctx context.Context, draft Draft, hash [32]byte, pieces []Piece) (Result, error)
	FindClip(ctx context.Context, sourceRef string) (id, folderID string, err error)
}

// Store runs that transaction as the person in Access.
type Store interface {
	InTx(ctx context.Context, access Access, fn func(Tx) error) error
	CreateFolder(ctx context.Context, access Access, name string) (string, error)
}

// Ingest stores a source, then its chunks. The same hash on a published
// revision does not call the summarizer or the embedder. An empty source
// stores nothing.
func Ingest(
	ctx context.Context,
	store Store,
	access Access,
	summarizer Summarizer,
	embedder Embedder,
	draft Draft,
) (Result, error) {
	if err := checkAccess(access); err != nil {
		return Result{}, err
	}
	if _, err := uuid.Parse(draft.FolderID); err != nil {
		return Result{}, ErrFolder
	}
	if draft.SourceID != "" {
		if _, err := uuid.Parse(draft.SourceID); err != nil {
			return Result{}, ErrFolder
		}
	}
	title := strings.TrimSpace(draft.Title)
	if title == "" {
		return Result{}, ErrTitle
	}
	if !utf8.ValidString(draft.Body) {
		return Result{}, ErrBody
	}
	pieces, err := chunkPieces(draft.Body)
	if err != nil {
		return Result{}, err
	}
	hash := sha256.Sum256([]byte(draft.Body))
	var result Result
	err = store.InTx(ctx, access, func(tx Tx) error {
		result = Result{}
		if draft.SourceID != "" {
			current, err := tx.Current(ctx, draft.FolderID, draft.SourceID)
			if err != nil {
				return err
			}
			if draft.Reingest && (!current.Found || current.Version != draft.Version) {
				return ErrReingest
			}
			if current.Found && current.Hash == hash && current.Revision > 0 {
				var status string
				if draft.Reingest {
					if status, err = tx.Resume(ctx, draft.FolderID, current); err != nil {
						return err
					}
				}
				result = Result{ID: current.ID, Revision: current.Revision, Skipped: true, Status: status}
				return nil
			}
		}
		ready, err := prepare(ctx, summarizer, embedder, slices.Clone(pieces))
		if err != nil {
			return err
		}
		lang := domain.DetectLanguage(draft.Body)
		for i := range ready {
			ready[i].Language = lang
		}
		toSave := draft
		toSave.Title = title
		result, err = tx.Save(ctx, toSave, hash, ready)
		return err
	})
	return result, err
}

// CreateFolder opens a private folder owned by the person in access.
func CreateFolder(ctx context.Context, store Store, access Access, name string) (string, error) {
	if err := checkAccess(access); err != nil {
		return "", err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return "", ErrName
	}
	return store.CreateFolder(ctx, access, name)
}

func checkAccess(access Access) error {
	if _, err := uuid.Parse(access.UserID); err != nil || strings.TrimSpace(access.Allow) == "" {
		return ErrAccess
	}
	return nil
}

// chunkPieces splits the body into verbatim pieces with their heading paths.
func chunkPieces(body string) ([]Piece, error) {
	parts, err := domain.Chunk(body)
	if err != nil {
		return nil, err
	}
	if len(parts) == 0 {
		return nil, domain.ErrEmpty
	}
	pieces := make([]Piece, len(parts))
	for i, part := range parts {
		pieces[i].Body = part.Body
		pieces[i].HeadingPath = part.HeadingPath
	}
	return pieces, nil
}

func prepare(ctx context.Context, summarizer Summarizer, embedder Embedder, pieces []Piece) ([]Piece, error) {
	texts := make([]string, len(pieces))
	for i := range pieces {
		if summarizer != nil {
			prefix, err := summarizer.Prefix(ctx, pieces[i].Body)
			if err != nil {
				prefix = ""
			}
			pieces[i].Prefix = quarantine(prefix)
		}
		texts[i] = EmbedText(pieces[i].Prefix, pieces[i].Body)
	}
	if embedder == nil {
		return pieces, nil
	}
	var model string
	for start := 0; start < len(texts); start += EmbeddingBatch {
		end := min(start+EmbeddingBatch, len(texts))
		gotModel, vectors, err := embedder.Embed(ctx, texts[start:end])
		if errors.Is(err, ErrNoEmbeddingModel) {
			return pieces, nil
		}
		if err != nil {
			return nil, err
		}
		if model != "" && model != gotModel || strings.TrimSpace(gotModel) == "" || len(vectors) != end-start {
			return nil, errors.New("knowledge: embed")
		}
		model = gotModel
		for i, vector := range vectors {
			if err := domain.VectorOK(vector); err != nil {
				return nil, err
			}
			pieces[start+i].Vector = vector
			pieces[start+i].Model = model
		}
	}
	return pieces, nil
}

func quarantine(prefix string) string {
	prefix = strings.TrimSpace(trustfence.NeutralizeSlot(prefix))
	if len(prefix) <= prefixBytes {
		return prefix
	}
	prefix = prefix[:prefixBytes]
	for prefix != "" && !utf8.ValidString(prefix) {
		prefix = prefix[:len(prefix)-1]
	}
	return prefix
}

// EmbedText is the exact text stored sources send to the embedding model.
func EmbedText(prefix, body string) string {
	if prefix == "" {
		return body
	}
	return prefix + "\n" + body
}
