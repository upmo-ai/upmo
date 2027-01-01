package app

const (
	// EnrichCap is the first chunk seq an enrichment run never reads.
	EnrichCap = 2000
	// DistillRoute is the route a workspace installs to turn enrichment on.
	// Only a route installed or visible to everyone counts.
	DistillRoute = "knowledge-distill"
)

// EnrichChunk is one chunk an enrichment run reads and writes a prefix for.
type EnrichChunk struct {
	Revision, Seq            int
	Title, HeadingPath, Body string
}

// EnrichCheck is what a run may do next. Live: a source with this id and run
// is visible. MayEdit: the person may edit it. Route: the distill route is
// shared. Chunk: nil unless asked and one is left.
type EnrichCheck struct {
	Live, MayEdit, Route bool
	Chunk                *EnrichChunk
}

// EnrichWrite is the outcome of one prefix write.
type EnrichWrite string

const (
	// EnrichWritten is a stored prefix.
	EnrichWritten EnrichWrite = "written"
	// EnrichRunGone is no live run this person may edit: the run ends.
	EnrichRunGone EnrichWrite = "run_gone"
	// EnrichPrefixThere is a chunk already written: the run moves on.
	EnrichPrefixThere EnrichWrite = "prefix_there"
	// EnrichModelMoved is a vector or model changed since the embed: embed once more.
	EnrichModelMoved EnrichWrite = "model_moved"
)
