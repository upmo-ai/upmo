// Package httpapi serves knowledge folders, ingest and search for a signed-in person.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/upmo-ai/upmo/internal/knowledge/app"
	"github.com/upmo-ai/upmo/internal/knowledge/domain"
	"github.com/upmo-ai/upmo/internal/platform/audit"
)

// Handler creates folders, ingests sources and searches through the existing store.
type Handler struct {
	Store   app.Store
	Pending app.PendingStore
	Folders app.FolderLister
	Mutate  app.FolderMutator
	Sources app.SourceLister
	Delete  app.SourceDeleter
	Finder  app.Finder
	Access  func(r *http.Request) (app.Access, bool)
	// Summarizer and Embedder are optional. Nil still stores verbatim chunks.
	Summarizer app.Summarizer
	Embedder   app.Embedder
	// EmbedFor binds a gateway embed client to the signed-in person when set.
	// It takes precedence over Embedder so the ledger records that user id.
	EmbedFor func(userID string) app.Embedder
	Reranker app.Reranker
	// Fetcher and Converter drive URL ingest. Nil refuses the URL route.
	Fetcher   app.URLFetcher
	Converter app.BodyConverter
	// Blobs stores original file upload bytes. Nil refuses new file uploads.
	Blobs interface {
		app.FileBlobs
		app.Originals
		Put(ctx context.Context, key string, raw []byte) error
	}
	// AfterAccept runs URL processing. Nil starts a goroutine.
	AfterAccept func(func())
	// Shares and Grants read and write a folder share. Nil refuses the share routes.
	Shares app.ShareBook
	Grants app.ShareGrants
	// StepUp reports whether the person behind r may share a folder. Nil refuses.
	StepUp func(r *http.Request) bool
}

// Mount registers the knowledge routes. guard runs first.
func (h Handler) Mount(mux *http.ServeMux, guard func(http.Handler) http.Handler) {
	wrap := func(next http.Handler) http.Handler {
		if guard == nil {
			return next
		}
		return guard(next)
	}
	mux.Handle("GET /api/knowledge/folders", wrap(http.HandlerFunc(h.listFolders)))
	mux.Handle("POST /api/knowledge/folders", wrap(http.HandlerFunc(h.createFolder)))
	mux.Handle("PATCH /api/knowledge/folders/{id}", wrap(http.HandlerFunc(h.renameFolder)))
	mux.Handle("DELETE /api/knowledge/folders/{id}", wrap(http.HandlerFunc(h.deleteFolder)))
	mux.Handle("GET /api/knowledge/folders/{id}/sources", wrap(http.HandlerFunc(h.listSources)))
	mux.Handle("GET /api/knowledge/folders/{id}/sources/{sourceID}", wrap(http.HandlerFunc(h.getSource)))
	mux.Handle("DELETE /api/knowledge/folders/{id}/sources/{sourceID}", wrap(http.HandlerFunc(h.deleteSource)))
	mux.Handle("POST /api/knowledge/folders/{id}/sources/{sourceID}/reingest", wrap(http.HandlerFunc(h.reingest)))
	mux.Handle("POST /api/knowledge/folders/{id}/sources", wrap(http.HandlerFunc(h.ingest)))
	mux.Handle("POST /api/knowledge/folders/{id}/sources/url", wrap(http.HandlerFunc(h.ingestURL)))
	mux.Handle("POST /api/knowledge/folders/{id}/sources/file", wrap(http.HandlerFunc(h.ingestFile)))
	mux.Handle("POST /api/knowledge/folders/{id}/sources/clip", wrap(http.HandlerFunc(h.ingestClip)))
	mux.Handle("GET /api/knowledge/search", wrap(http.HandlerFunc(h.searchFolders)))
	mux.Handle("GET /api/knowledge/folders/{id}/search", wrap(http.HandlerFunc(h.search)))
	mux.Handle("GET /api/knowledge/folders/{id}/share", wrap(http.HandlerFunc(h.share)))
	mux.Handle("PUT /api/knowledge/folders/{id}/share", wrap(http.HandlerFunc(h.putShare)))
}

func (h Handler) getSource(w http.ResponseWriter, r *http.Request) {
	access, ok := h.person(w, r)
	if !ok {
		return
	}
	source, err := app.ViewSource(r.Context(), h.Sources, access, r.PathValue("id"), r.PathValue("sourceID"))
	if refuse(w, err) {
		return
	}
	body := map[string]any{
		"id":         source.ID,
		"title":      source.Title,
		"body":       source.Body,
		"kind":       source.Kind,
		"source_ref": source.SourceRef,
		"provenance": source.Provenance,
		"status":     source.Status,
		"revision":   source.Revision,
		"updated_at": source.UpdatedAt,
	}
	if source.Error != "" {
		body["error"] = source.Error
	}
	writeJSON(w, http.StatusOK, body)
}

func (h Handler) deleteSource(w http.ResponseWriter, r *http.Request) {
	access, ok := h.person(w, r)
	if !ok {
		return
	}
	err := app.DeleteSource(r.Context(), h.Delete, h.Blobs, access, r.PathValue("id"), r.PathValue("sourceID"))
	if refuse(w, err) {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h Handler) reingest(w http.ResponseWriter, r *http.Request) {
	access, ok := h.person(w, r)
	if !ok {
		return
	}
	if h.Store == nil || h.Pending == nil || h.Sources == nil {
		writeError(w, http.StatusInternalServerError, "knowledge")
		return
	}
	result, err := app.Reingest(
		r.Context(),
		&httpReingest{Store: h.Store, Pending: h.Pending, Sources: h.Sources},
		access,
		h.Fetcher,
		h.Converter,
		h.Summarizer,
		h.embedder(access.UserID),
		h.Blobs,
		r.PathValue("id"),
		r.PathValue("sourceID"),
		h.AfterAccept,
	)
	if refuse(w, err) {
		return
	}
	if result.Async {
		writeJSON(w, http.StatusAccepted, map[string]any{
			"id":     result.ID,
			"status": result.Status,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":       result.ID,
		"status":   result.Status,
		"revision": result.Revision,
		"chunks":   result.Chunks,
	})
}

// httpReingest joins the handler dependencies behind app.ReingestStore.
type httpReingest struct {
	Store   app.Store
	Pending app.PendingStore
	Sources app.SourceLister
}

func (h *httpReingest) InTx(ctx context.Context, access app.Access, fn func(app.Tx) error) error {
	return h.Store.InTx(ctx, access, fn)
}

func (h *httpReingest) CreateFolder(ctx context.Context, access app.Access, name string) (string, error) {
	return h.Store.CreateFolder(ctx, access, name)
}

func (h *httpReingest) CreatePending(ctx context.Context, access app.Access, pending app.Pending) (string, string, error) {
	return h.Pending.CreatePending(ctx, access, pending)
}

func (h *httpReingest) MarkFailed(ctx context.Context, access app.Access, sourceID, version, message string) error {
	return h.Pending.MarkFailed(ctx, access, sourceID, version, message)
}

func (h *httpReingest) ResetPending(ctx context.Context, access app.Access, sourceID, version string) (string, error) {
	return h.Pending.ResetPending(ctx, access, sourceID, version)
}

func (h *httpReingest) SetBlobKey(ctx context.Context, access app.Access, sourceID, version, blobKey string) (string, error) {
	return h.Pending.SetBlobKey(ctx, access, sourceID, version, blobKey)
}

func (h *httpReingest) ListSources(ctx context.Context, access app.Access, folderID string) ([]app.Source, error) {
	return h.Sources.ListSources(ctx, access, folderID)
}

func (h *httpReingest) ViewSource(ctx context.Context, access app.Access, folderID, sourceID string) (app.SourceDetail, error) {
	return h.Sources.ViewSource(ctx, access, folderID, sourceID)
}

func (h Handler) listSources(w http.ResponseWriter, r *http.Request) {
	access, ok := h.person(w, r)
	if !ok {
		return
	}
	sources, err := app.ListSources(r.Context(), h.Sources, access, r.PathValue("id"))
	if refuse(w, err) {
		return
	}
	body := make([]map[string]any, 0, len(sources))
	for _, source := range sources {
		row := map[string]any{
			"id":         source.ID,
			"title":      source.Title,
			"kind":       source.Kind,
			"source_ref": source.SourceRef,
			"provenance": source.Provenance,
			"status":     source.Status,
			"revision":   source.Revision,
			"updated_at": source.UpdatedAt,
		}
		if source.Error != "" {
			row["error"] = source.Error
		}
		body = append(body, row)
	}
	writeJSON(w, http.StatusOK, body)
}

func (h Handler) listFolders(w http.ResponseWriter, r *http.Request) {
	access, ok := h.person(w, r)
	if !ok {
		return
	}
	folders, err := app.ListFolders(r.Context(), h.Folders, access)
	if refuse(w, err) {
		return
	}
	body := make([]map[string]any, 0, len(folders))
	for _, folder := range folders {
		body = append(body, map[string]any{
			"id":           folder.ID,
			"name":         folder.Name,
			"source_count": folder.SourceCount,
			"updated_at":   folder.UpdatedAt,
			"can_edit":     folder.CanEdit,
		})
	}
	writeJSON(w, http.StatusOK, body)
}

func (h Handler) createFolder(w http.ResponseWriter, r *http.Request) {
	access, ok := h.person(w, r)
	if !ok {
		return
	}
	var input struct {
		Name *string `json:"name"`
	}
	if json.NewDecoder(r.Body).Decode(&input) != nil || input.Name == nil {
		writeError(w, http.StatusBadRequest, "a folder needs a name")
		return
	}
	id, err := app.CreateFolder(r.Context(), h.Store, access, *input.Name)
	if refuse(w, err) {
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"id": id})
}

func (h Handler) renameFolder(w http.ResponseWriter, r *http.Request) {
	access, ok := h.person(w, r)
	if !ok {
		return
	}
	if h.Mutate == nil {
		writeError(w, http.StatusInternalServerError, "knowledge")
		return
	}
	var input struct {
		Name *string `json:"name"`
	}
	if json.NewDecoder(r.Body).Decode(&input) != nil || input.Name == nil {
		writeError(w, http.StatusBadRequest, "a folder needs a name")
		return
	}
	err := app.RenameFolder(r.Context(), h.Mutate, access, r.PathValue("id"), *input.Name)
	if refuse(w, err) {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h Handler) deleteFolder(w http.ResponseWriter, r *http.Request) {
	access, ok := h.person(w, r)
	if !ok {
		return
	}
	if h.Mutate == nil {
		writeError(w, http.StatusInternalServerError, "knowledge")
		return
	}
	err := app.DeleteFolder(r.Context(), h.Mutate, h.Blobs, access, r.PathValue("id"))
	if refuse(w, err) {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h Handler) ingest(w http.ResponseWriter, r *http.Request) {
	access, ok := h.person(w, r)
	if !ok {
		return
	}
	var input struct {
		Title    *string `json:"title"`
		Body     *string `json:"body"`
		SourceID string  `json:"source_id"`
	}
	if json.NewDecoder(r.Body).Decode(&input) != nil || input.Title == nil || input.Body == nil {
		writeError(w, http.StatusBadRequest, "a source needs a title and body")
		return
	}
	result, err := app.Ingest(r.Context(), h.Store, access, h.Summarizer, h.embedder(access.UserID), app.Draft{
		FolderID: r.PathValue("id"),
		SourceID: input.SourceID,
		Title:    *input.Title,
		Body:     *input.Body,
	})
	if refuse(w, err) {
		return
	}
	status := http.StatusCreated
	if result.Skipped {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]any{
		"id":       result.ID,
		"revision": result.Revision,
		"chunks":   result.Chunks,
		"skipped":  result.Skipped,
	})
}

func (h Handler) ingestURL(w http.ResponseWriter, r *http.Request) {
	access, ok := h.person(w, r)
	if !ok {
		return
	}
	if h.Pending == nil || h.Fetcher == nil || h.Converter == nil {
		writeError(w, http.StatusInternalServerError, "knowledge")
		return
	}
	var input struct {
		URL   *string `json:"url"`
		Title string  `json:"title"`
	}
	if json.NewDecoder(r.Body).Decode(&input) != nil || input.URL == nil {
		writeError(w, http.StatusBadRequest, "a source needs a url")
		return
	}
	folderID := r.PathValue("id")
	pending, err := app.IngestURL(r.Context(), h.Pending, access, app.URLDraft{
		FolderID: folderID,
		URL:      *input.URL,
		Title:    input.Title,
	})
	if refuse(w, err) {
		return
	}
	rawURL := strings.TrimSpace(*input.URL)
	title := input.Title
	sourceID := pending.ID
	run := h.AfterAccept
	if run == nil {
		run = func(fn func()) { go fn() }
	}
	embedder := h.embedder(access.UserID)
	// The fetch and the publish run after the response, so their writes record
	// the system as the actor, with the run credential of the ingest.
	run(func() {
		_ = app.ProcessURL(
			audit.WithRunner(context.Background(), audit.CredentialRun),
			h.Pending,
			h.Store,
			access,
			h.Fetcher,
			h.Converter,
			h.Summarizer,
			embedder,
			folderID,
			sourceID,
			pending.Version,
			rawURL,
			title,
		)
	})
	writeJSON(w, http.StatusAccepted, map[string]any{
		"id":     pending.ID,
		"status": pending.Status,
	})
}

func (h Handler) ingestFile(w http.ResponseWriter, r *http.Request) {
	access, ok := h.person(w, r)
	if !ok {
		return
	}
	if h.Pending == nil || h.Converter == nil || h.Blobs == nil {
		writeError(w, http.StatusInternalServerError, "knowledge")
		return
	}
	const maxMemory = 32 << 20
	r.Body = http.MaxBytesReader(w, r.Body, maxMemory+1<<20)
	if err := r.ParseMultipartForm(maxMemory); err != nil { //nolint:gosec // body is capped by MaxBytesReader above
		writeError(w, http.StatusBadRequest, "a source needs a file")
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, "a source needs a file")
		return
	}
	defer func() { _ = file.Close() }()
	raw, err := io.ReadAll(io.LimitReader(file, maxMemory+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "a source needs a file")
		return
	}
	folderID := r.PathValue("id")
	title := r.FormValue("title")
	name := header.Filename
	pending, err := app.IngestFile(r.Context(), h.Pending, access, app.FileDraft{
		FolderID: folderID,
		Title:    title,
		Name:     name,
		Bytes:    raw,
	})
	if refuse(w, err) {
		return
	}
	sourceID := pending.ID
	if err := h.Blobs.Put(r.Context(), sourceID, raw); err != nil {
		_ = h.Pending.MarkFailed(r.Context(), access, sourceID, pending.Version, "storage failed")
		writeError(w, http.StatusInternalServerError, "knowledge")
		return
	}
	version, err := h.Pending.SetBlobKey(r.Context(), access, sourceID, pending.Version, sourceID)
	if err != nil {
		_ = h.Blobs.Remove(r.Context(), sourceID)
		_ = h.Pending.MarkFailed(r.Context(), access, sourceID, pending.Version, "storage failed")
		writeError(w, http.StatusInternalServerError, "knowledge")
		return
	}
	run := h.AfterAccept
	if run == nil {
		run = func(fn func()) { go fn() }
	}
	embedder := h.embedder(access.UserID)
	// The conversion and the publish run after the response, so their writes
	// record the system as the actor, with the run credential of the ingest.
	run(func() {
		_ = app.ProcessFile(
			audit.WithRunner(context.Background(), audit.CredentialRun),
			h.Pending,
			h.Store,
			access,
			h.Converter,
			h.Summarizer,
			embedder,
			folderID,
			sourceID,
			version,
			name,
			title,
			raw,
		)
	})
	writeJSON(w, http.StatusAccepted, map[string]any{
		"id":     pending.ID,
		"status": pending.Status,
	})
}

func (h Handler) ingestClip(w http.ResponseWriter, r *http.Request) {
	access, ok := h.person(w, r)
	if !ok {
		return
	}
	var input struct {
		URL      *string `json:"url"`
		Markdown *string `json:"markdown"`
		Title    string  `json:"title"`
	}
	if json.NewDecoder(r.Body).Decode(&input) != nil || input.URL == nil || input.Markdown == nil {
		writeError(w, http.StatusBadRequest, "a clip needs a url and markdown")
		return
	}
	result, err := app.IngestClip(r.Context(), h.Store, access, h.Summarizer, h.embedder(access.UserID), app.ClipDraft{
		FolderID: r.PathValue("id"),
		URL:      *input.URL,
		Title:    input.Title,
		Markdown: *input.Markdown,
	})
	if refuse(w, err) {
		return
	}
	status := http.StatusCreated
	if result.Skipped {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]any{
		"id":       result.ID,
		"revision": result.Revision,
		"chunks":   result.Chunks,
		"skipped":  result.Skipped,
	})
}

func (h Handler) search(w http.ResponseWriter, r *http.Request) {
	access, ok := h.person(w, r)
	if !ok {
		return
	}
	hits, err := app.Search(r.Context(), h.Finder, h.embedder(access.UserID), h.Reranker, access, r.PathValue("id"), r.URL.Query().Get("q"))
	if refuse(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, hitBodies(hits))
}

// searchFolders searches every folder the person may view, or the
// comma-separated folders asked for.
func (h Handler) searchFolders(w http.ResponseWriter, r *http.Request) {
	access, ok := h.person(w, r)
	if !ok {
		return
	}
	query := r.URL.Query()
	var folders []string
	if raw := strings.TrimSpace(query.Get("folders")); raw != "" {
		folders = strings.Split(raw, ",")
	}
	req, err := app.NewSearchRequest(query.Get("q"), folders, nil, query.Get("from"), query.Get("to"))
	if refuse(w, err) {
		return
	}
	found, err := app.SearchFolders(r.Context(), h.Finder, h.embedder(access.UserID), h.Reranker, access, req)
	if refuse(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"hits":     hitBodies(found.Hits),
		"unranked": found.Unranked,
		"message":  found.Message,
	})
}

func hitBodies(hits []app.Hit) []map[string]any {
	body := make([]map[string]any, 0, len(hits))
	for _, hit := range hits {
		body = append(body, map[string]any{
			"id":          hit.ID(),
			"source_id":   hit.SourceID,
			"revision":    hit.Revision,
			"seq":         hit.Seq,
			"title":       hit.Title,
			"folder_id":   hit.FolderID,
			"folder_name": hit.FolderName,
			"updated_at":  hit.UpdatedAt,
			"body":        hit.Body,
			"provenance":  hit.Provenance,
		})
	}
	return body
}

func (h Handler) embedder(userID string) app.Embedder {
	if h.EmbedFor != nil {
		return h.EmbedFor(userID)
	}
	return h.Embedder
}

func (h Handler) person(w http.ResponseWriter, r *http.Request) (app.Access, bool) {
	if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		writeError(w, http.StatusForbidden, "needs a signed-in person")
		return app.Access{}, false
	}
	w.Header().Set("Cache-Control", "no-store")
	if h.Access == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return app.Access{}, false
	}
	access, ok := h.Access(r)
	if !ok || access.UserID == "" {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return app.Access{}, false
	}
	if access.Allow == "" {
		writeError(w, http.StatusForbidden, "unauthorized")
		return app.Access{}, false
	}
	return access, true
}

func refuse(w http.ResponseWriter, err error) bool {
	if err == nil {
		return false
	}
	var refusal domain.ShareRefusal
	if errors.As(err, &refusal) {
		writeError(w, http.StatusBadRequest, refusal.Text)
		return true
	}
	switch {
	case errors.Is(err, app.ErrAccess):
		writeError(w, http.StatusForbidden, "unauthorized")
	case errors.Is(err, app.ErrGone):
		writeError(w, http.StatusNotFound, "not found")
	case errors.Is(err, app.ErrFolder), errors.Is(err, app.ErrTitle), errors.Is(err, app.ErrName), errors.Is(err, app.ErrQuery), errors.Is(err, app.ErrDates), errors.Is(err, app.ErrURL), errors.Is(err, app.ErrURLBlocked), errors.Is(err, app.ErrFile), errors.Is(err, app.ErrFileSize), errors.Is(err, app.ErrReingest), errors.Is(err, domain.ErrEmpty):
		writeError(w, http.StatusBadRequest, "the knowledge input was refused")
	default:
		writeError(w, http.StatusInternalServerError, "knowledge")
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, text string) {
	writeJSON(w, status, map[string]string{"error": text})
}
