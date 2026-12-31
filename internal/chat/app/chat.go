package app

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/upmo-ai/upmo/internal/chat/domain"
	"github.com/upmo-ai/upmo/internal/platform/trustfence"
)

const (
	// DefaultConvertTimeout bounds attachment-to-markdown conversion for one line.
	DefaultConvertTimeout = 30 * time.Second
	// MaxConvertedMarkdownBytes caps one converted markdown body before rune truncation.
	MaxConvertedMarkdownBytes = 1 << 20
	maxFindingBytes           = 262144
)

// BodyConverter turns uploaded attachment bytes into markdown text.
type BodyConverter interface {
	ToMarkdown(ctx context.Context, contentType string, body []byte) (string, error)
}

var (
	// ErrAccess is a missing person or an empty allow list.
	ErrAccess = errors.New("chat: access")
	// ErrChat is a chat id that is not a UUID.
	ErrChat = errors.New("chat: chat")
	// ErrGone is a chat this person cannot see.
	ErrGone = errors.New("chat: no such chat")
	// ErrSay is a chat this person can see but not write to.
	ErrSay = errors.New("chat: say")
	// ErrNoLine is a line that is not in the chat.
	ErrNoLine = errors.New("chat: no such line")
	// ErrRetry is a line that is not a failed reply, or one that a later
	// reply has already answered.
	ErrRetry = errors.New("chat: retry")
	// ErrBusy is a chat with a reply already running in it.
	ErrBusy = errors.New("chat: reply under way")
	// ErrReplies is a chat that gets no replies in this install.
	ErrReplies     = errors.New("chat: replies are off")
	ErrNoHold      = errors.New("chat: no such hold")
	ErrHoldDecided = errors.New("chat: hold already decided")
	// ErrTool is a tool name that cannot be an allowance: empty, over 120
	// runes, or with a slash or a control character.
	ErrTool = errors.New("chat: tool")
	// ErrNoAllowance is a tool this person has not allowed for the chat.
	ErrNoAllowance = errors.New("chat: no such allowance")
)

// Access is the signed-in person and the allow list on this call.
// Teams, SharedView and SharedEdit are uuid array literals; empty is "{}".
type Access struct {
	UserID     string
	Allow      string
	Teams      string
	SharedView string
	SharedEdit string
}

// Picks are what a person chose for one line in the composer: the gateway
// route, the model pinned (a provider account and a model id, both or
// neither) and the agent. Empty means no pick. They are stored on the user
// line, so a retry and the history can show them.
type Picks struct {
	Route       string
	PinAccount  string
	PinModel    string
	AgentID     string
	Attachments []domain.Attachment
}

// None reports that nothing was picked.
func (p Picks) None() bool {
	return p.Route == "" && p.PinAccount == "" && p.PinModel == "" && p.AgentID == "" && len(p.Attachments) == 0
}

// Line is one stored line of a chat. A user line carries no model and no cost,
// and the picks it was sent with. An assistant line is done or failed, says
// which user line it answers, and when failed lists the models tried and why
// each failed.
type Line struct {
	ID           string
	Seq          int
	Role         string
	Body         string
	AuthorID     *string
	AuthorName   *string
	AuthorAvatar *string
	Model        *string
	Tokens       int
	InputTokens  *int
	OutputTokens *int
	// CacheRead, CacheWrite and Reasoning are null with the other token
	// counts when the usage never arrived. Reasoning is part of the output.
	CacheRead    *int
	CacheWrite   *int
	Reasoning    *int
	DurationMS   *int64
	CostMicroUSD *int64
	// PriceSource names where a known cost came from; Estimated says the
	// gateway estimated it. ContextWindow is the reply model's window, and
	// ContextTokens the size of its last model call, null when unknown.
	PriceSource   *string
	Estimated     bool
	ContextWindow *int
	ContextTokens *int
	At            time.Time
	Status        string
	ReplyTo       *string
	Attempts      []domain.Attempt
	Attachments   []domain.Attachment
	// Citations, on an assistant line, are the knowledge chunks it cites.
	Citations []domain.Citation
	// Picks are set on a user line, each only when the person made it.
	Route      *string
	PinAccount *string
	PinModel   *string
	AgentID    *string
	// Pending is set on a user line that has no stored reply yet, done or failed.
	Pending bool
	Turns   []Turn
	// AskerID is the author of the user line a reply answers. It never goes
	// on the wire.
	AskerID string
}

type Turn struct {
	Seq                          int
	Role, Body, ToolName, ToolID string
	ToolCalls                    []byte
	IsError, Offloaded, Tainted  bool
	Redacted                     bool
}

// ChatSummary is one chat in a list: its derived title and preview, and when
// it was last active.
type ChatSummary struct {
	ID           string
	Title        string
	Preview      string
	LastActivity time.Time
}

// Chat is one owned chat and its lines, oldest first.
type Chat struct {
	ID        string
	Title     string
	Lines     []Line
	CanEdit   bool
	CanDelete bool
	// Tainted and PrivateRead are what the chat has read so far: untrusted
	// text, and another person's private data. They only turn on.
	Tainted     bool
	PrivateRead bool
	Hold        *Hold
}

type HoldCall struct {
	CallID, ToolName, Op, Action, Preview string
	UntrustedOrigin                       bool
}
type Hold struct {
	ID, LineID, Reason, Action, Preview string
	UntrustedOrigin, CanAllowForChat    bool
	Calls                               []HoldCall
}

// Book stores chats and their lines.
type Book interface {
	Open(ctx context.Context, access Access) (ChatSummary, error)
	List(ctx context.Context, access Access) ([]ChatSummary, error)
	Search(ctx context.Context, access Access, query string) ([]ChatSummary, error)
	Rename(ctx context.Context, access Access, chatID, title string) (ChatSummary, error)
	Say(ctx context.Context, access Access, chatID, body string, picks Picks) error
	Retry(ctx context.Context, access Access, chatID, lineID string, picks *Picks) error
	Branch(ctx context.Context, access Access, chatID, upToLineID string, retry bool, picks *Picks) (ChatSummary, error)
	Stop(ctx context.Context, access Access, chatID string) error
	Delete(ctx context.Context, access Access, chatID string) error
	Read(ctx context.Context, access Access, chatID string) (Chat, error)
	Image(ctx context.Context, access Access, chatID, imageID string) (Image, error)
	ApproveHold(ctx context.Context, access Access, chatID, holdID string, allowForChat bool) error
	DenyHold(ctx context.Context, access Access, chatID, holdID string) error
	ListAllowances(ctx context.Context, access Access, chatID string) ([]Allowance, error)
	RevokeAllowance(ctx context.Context, access Access, chatID, tool string) error
}

// Image is one stored chat image returned to an authorized viewer.
type Image struct {
	ID    string
	MIME  string
	Bytes []byte
}

// Allowance is one tool a person allowed for a chat, and when.
type Allowance struct {
	Tool      string
	CreatedAt time.Time
}

// ListAllowances returns the tools this person allowed for a chat they can
// view, oldest first. It is never nil.
func ListAllowances(ctx context.Context, book Book, access Access, chatID string) ([]Allowance, error) {
	if err := caller(access); err != nil {
		return nil, err
	}
	if _, err := uuid.Parse(chatID); err != nil {
		return nil, ErrChat
	}
	got, err := book.ListAllowances(ctx, access, chatID)
	if err != nil {
		return nil, err
	}
	if got == nil {
		got = []Allowance{}
	}
	return got, nil
}

// RevokeAllowance takes back one tool this person allowed for a chat they can
// edit. The tool is checked before the chat.
func RevokeAllowance(ctx context.Context, book Book, access Access, chatID, tool string) error {
	if err := caller(access); err != nil {
		return err
	}
	if !allowanceTool(tool) {
		return ErrTool
	}
	if _, err := uuid.Parse(chatID); err != nil {
		return ErrChat
	}
	return book.RevokeAllowance(ctx, access, chatID, tool)
}

// allowanceTool reports whether tool can name an allowance: 1 to 120 runes of
// valid UTF-8, no slash and no control character.
func allowanceTool(tool string) bool {
	n := utf8.RuneCountInString(tool)
	return n >= 1 && n <= 120 && utf8.ValidString(tool) &&
		!strings.ContainsFunc(tool, func(r rune) bool { return r == '/' || unicode.IsControl(r) })
}

func ApproveHold(ctx context.Context, book Book, access Access, chatID, holdID string, allowForChat bool) error {
	if err := caller(access); err != nil {
		return err
	}
	if _, err := uuid.Parse(chatID); err != nil {
		return ErrChat
	}
	if _, err := uuid.Parse(holdID); err != nil {
		return ErrNoHold
	}
	if !slices.Contains(strings.Split(access.Allow, ","), "chat:edit") {
		return ErrSay
	}
	return book.ApproveHold(ctx, access, chatID, holdID, allowForChat)
}

func DenyHold(ctx context.Context, book Book, access Access, chatID, holdID string) error {
	if err := caller(access); err != nil {
		return err
	}
	if _, err := uuid.Parse(chatID); err != nil {
		return ErrChat
	}
	if _, err := uuid.Parse(holdID); err != nil {
		return ErrNoHold
	}
	if !slices.Contains(strings.Split(access.Allow, ","), "chat:edit") {
		return ErrSay
	}
	return book.DenyHold(ctx, access, chatID, holdID)
}

// Stop ends the running reply of a chat.
func Stop(ctx context.Context, book Book, access Access, chatID string) error {
	if err := caller(access); err != nil {
		return err
	}
	if _, err := uuid.Parse(chatID); err != nil {
		return ErrChat
	}
	return book.Stop(ctx, access, chatID)
}

// Delete removes a chat owned by access.UserID.
func Delete(ctx context.Context, book Book, access Access, chatID string) error {
	if err := caller(access); err != nil {
		return err
	}
	if _, err := uuid.Parse(chatID); err != nil {
		return ErrChat
	}
	if !slices.Contains(strings.Split(access.Allow, ","), "chat:delete") {
		return ErrAccess
	}
	return book.Delete(ctx, access, chatID)
}

// Rename changes a chat's custom title. The store answers a chat this person
// can only view with ErrSay, so the handler can answer 403.
func Rename(ctx context.Context, book Book, access Access, chatID, title string) (ChatSummary, error) {
	if err := caller(access); err != nil {
		return ChatSummary{}, err
	}
	if _, err := uuid.Parse(chatID); err != nil {
		return ChatSummary{}, ErrChat
	}
	clean, err := domain.CustomTitle(trustfence.NeutralizeSlot(title))
	if err != nil {
		return ChatSummary{}, err
	}
	return book.Rename(ctx, access, chatID, clean)
}

// Open starts a chat for this person. The profile stays in memory and is read when a turn is built.
// It does not open a login session.
func Open(ctx context.Context, book Book, access Access) (ChatSummary, error) {
	if err := caller(access); err != nil {
		return ChatSummary{}, err
	}
	// The database would refuse the insert for a person without chat:create
	// and the handler would answer 500; refuse here so it is a 403.
	if !slices.Contains(strings.Split(access.Allow, ","), "chat:create") {
		return ChatSummary{}, ErrAccess
	}
	return book.Open(ctx, access)
}

// List returns the chats this person can view, newest activity first.
func List(ctx context.Context, book Book, access Access) ([]ChatSummary, error) {
	return Search(ctx, book, access, "")
}

// Search returns the chats this person can view whose title or line body
// matches the query, newest activity first. An empty query lists all.
func Search(ctx context.Context, book Book, access Access, query string) ([]ChatSummary, error) {
	if err := caller(access); err != nil {
		return nil, err
	}
	q, err := domain.SearchQuery(query)
	if err != nil {
		return nil, err
	}
	var got []ChatSummary
	if q == "" {
		got, err = book.List(ctx, access)
	} else {
		got, err = book.Search(ctx, access, q)
	}
	if err != nil {
		return nil, err
	}
	if got == nil {
		got = []ChatSummary{}
	}
	return got, nil
}

// Say appends one line. picks say how it is answered: the route, the pinned
// model and the agent. An empty route takes the install's chat route.
func Say(ctx context.Context, book Book, access Access, chatID, body string, picks Picks) error {
	if err := caller(access); err != nil {
		return err
	}
	if _, err := uuid.Parse(chatID); err != nil {
		return ErrChat
	}
	body, err := domain.Line(strings.TrimSpace(trustfence.NeutralizeSlot(body)))
	if err != nil {
		return err
	}
	picks, err = cleanPicks(picks)
	if err != nil {
		return err
	}
	return book.Say(ctx, access, chatID, body, picks)
}

// Retry asks again for the reply to the user line that a failed assistant
// line left unanswered. picks are the ones made now; with none given the
// picks stored on the user line are used again, and an empty route then
// takes the install's chat route.
func Retry(ctx context.Context, book Book, access Access, chatID, lineID string, picks *Picks) error {
	if err := caller(access); err != nil {
		return err
	}
	if _, err := uuid.Parse(chatID); err != nil {
		return ErrChat
	}
	if _, err := uuid.Parse(lineID); err != nil {
		return ErrNoLine
	}
	if picks == nil {
		return book.Retry(ctx, access, chatID, lineID, nil)
	}
	cleaned, err := cleanPicks(*picks)
	if err != nil {
		return err
	}
	return book.Retry(ctx, access, chatID, lineID, &cleaned)
}

// Branch copies a chat up to one line into a new private chat. retry asks for
// a new reply on the cloned user line.
func Branch(ctx context.Context, book Book, access Access, chatID, upToLineID string, retry bool, picks *Picks) (ChatSummary, error) {
	if err := caller(access); err != nil {
		return ChatSummary{}, err
	}
	if _, err := uuid.Parse(chatID); err != nil {
		return ChatSummary{}, ErrChat
	}
	if _, err := uuid.Parse(upToLineID); err != nil {
		return ChatSummary{}, ErrChat
	}
	if !slices.Contains(strings.Split(access.Allow, ","), "chat:create") {
		return ChatSummary{}, ErrAccess
	}
	if picks == nil {
		return book.Branch(ctx, access, chatID, upToLineID, retry, nil)
	}
	cleaned, err := cleanPicks(*picks)
	if err != nil {
		return ChatSummary{}, err
	}
	return book.Branch(ctx, access, chatID, upToLineID, retry, &cleaned)
}

// cleanPicks checks each pick of a line.
func cleanPicks(picks Picks) (Picks, error) {
	route, err := domain.Route(picks.Route)
	if err != nil {
		return Picks{}, err
	}
	account, model, err := domain.Pin(picks.PinAccount, picks.PinModel)
	if err != nil {
		return Picks{}, err
	}
	agent, err := domain.Agent(picks.AgentID)
	if err != nil {
		return Picks{}, err
	}
	if len(picks.Attachments) > domain.MaxAttachments {
		return Picks{}, domain.ErrAttachment
	}
	return Picks{
		Route:       route,
		PinAccount:  account,
		PinModel:    model,
		AgentID:     agent,
		Attachments: picks.Attachments,
	}, nil
}

// ConvertAttachments validates raw files, extracts markdown under a bounded wall-time
// timeout, caps each extracted body, and wraps it in an untrusted fence.
func ConvertAttachments(ctx context.Context, converter BodyConverter, raw []domain.RawAttachment) ([]domain.Attachment, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	checked, err := domain.CheckAttachments(raw)
	if err != nil {
		return nil, err
	}
	cctx, cancel := context.WithTimeout(ctx, DefaultConvertTimeout)
	defer cancel()
	for i := range checked {
		if checked[i].IsImage() {
			continue
		}
		if converter == nil {
			return nil, domain.ErrAttachment
		}
		markdown, err := converter.ToMarkdown(cctx, checked[i].Mime, raw[i].Bytes)
		if err != nil {
			return nil, domain.ErrAttachment
		}
		markdown = trimBytesOnRuneBoundary(markdown, MaxConvertedMarkdownBytes)
		markdown = trimRunes(markdown, domain.MaxExtractedRunes)
		checked[i].Extracted = wrapAttachmentBounded(markdown)
	}
	return checked, nil
}

func trimBytesOnRuneBoundary(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func trimRunes(s string, maxRunes int) string {
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	i := 0
	for count := 0; count < maxRunes && i < len(s); count++ {
		_, size := utf8.DecodeRuneInString(s[i:])
		i += size
	}
	return s[:i]
}

func wrapAttachmentBounded(markdown string) string {
	wrapped := trustfence.Wrap(trustfence.TagUntrust, "attachment", markdown)
	if len(wrapped) <= maxFindingBytes {
		return wrapped
	}
	runes := []rune(markdown)
	lo, hi := 0, len(runes)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if len(trustfence.Wrap(trustfence.TagUntrust, "attachment", string(runes[:mid]))) <= maxFindingBytes {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return trustfence.Wrap(trustfence.TagUntrust, "attachment", string(runes[:lo]))
}

// Read returns the chat and its lines in order.
func Read(ctx context.Context, book Book, access Access, chatID string) (Chat, error) {
	if err := caller(access); err != nil {
		return Chat{}, err
	}
	if _, err := uuid.Parse(chatID); err != nil {
		return Chat{}, ErrChat
	}
	got, err := book.Read(ctx, access, chatID)
	if err != nil {
		return Chat{}, err
	}
	if got.Lines == nil {
		got.Lines = []Line{}
	}
	for i := range got.Lines {
		got.Lines[i] = MaskLimitFacts(got.Lines[i], access.UserID)
	}
	return got, nil
}

func caller(access Access) error {
	if _, err := uuid.Parse(access.UserID); err != nil || access.Allow == "" {
		return ErrAccess
	}
	return nil
}
