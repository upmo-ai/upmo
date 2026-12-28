package agentloop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/upmo-ai/upmo/internal/platform/trustfence"
)

// SandboxCommand describes a command executed inside a sandbox.
type SandboxCommand struct {
	Args    []string
	Dir     string
	Timeout time.Duration
}

// SandboxOutput holds command output and exit status from a sandbox.
type SandboxOutput struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// SandboxManager is the port for lazy sandboxd seat provisioning and execution.
type SandboxManager interface {
	EnsureSeat(ctx context.Context, run *RunState) (seatID string, err error)
	Exec(ctx context.Context, seatID string, cmd SandboxCommand) (SandboxOutput, error)
	ReadFile(ctx context.Context, seatID, path string) ([]byte, error)
	WriteFile(ctx context.Context, seatID, path string, data []byte) error
}

// SandboxReplacer is optional on a SandboxManager. A manager that replaced
// the seat during the last call returns the new seat and a note once, else
// "", "".
type SandboxReplacer interface {
	Replaced() (seatID, note string)
}

// KnowledgeQuery is the arguments of search_knowledge. No folders means every
// folder the person may view.
type KnowledgeQuery struct {
	Query   string   `json:"query"`
	Folders []string `json:"folders"`
	From    string   `json:"from"`
	To      string   `json:"to"`
}

// KnowledgeHit is one knowledge search chunk with what a model needs to cite it.
type KnowledgeHit struct {
	ID         string `json:"id"`
	SourceID   string `json:"source_id"`
	Revision   int    `json:"revision"`
	Seq        int    `json:"seq"`
	Title      string `json:"title"`
	FolderID   string `json:"folder_id"`
	FolderName string `json:"folder_name"`
	UpdatedAt  string `json:"updated_at"`
	Body       string `json:"body"`
	Untrusted  bool   `json:"untrusted"`
}

// KnowledgeResult is what search_knowledge answers with.
type KnowledgeResult struct {
	Hits     []KnowledgeHit `json:"hits"`
	Unranked bool           `json:"unranked"`
	Message  string         `json:"message,omitempty"`
}

// KnowledgeSearcher searches curated/web knowledge folders for a run. Hits
// carry raw text; the executor fences the untrusted ones.
type KnowledgeSearcher interface {
	Search(ctx context.Context, run *RunState, q KnowledgeQuery) (KnowledgeResult, error)
}

// LessonOpener opens one non-inline house rule on demand.
type LessonOpener interface {
	OpenLesson(ctx context.Context, agentID, lessonID string) (Lesson, error)
}

// MemorySearcher searches confirmed user memory facts.
type MemorySearcher interface {
	SearchMemory(ctx context.Context, userID, query string) (text string, untrusted bool, private bool, err error)
}

// ToolHandler executes one direct in-process tool call.
type ToolHandler func(ctx context.Context, run *RunState, call ToolCall) (ToolResult, error)

// Executor dispatches direct in-process tools and lazy sandbox tools.
type Executor interface {
	Execute(ctx context.Context, run *RunState, call ToolCall) (ToolResult, error)
}

// IsSandboxTool reports whether toolName requires a sandbox seat.
func IsSandboxTool(toolName string) bool {
	switch strings.ToLower(strings.TrimSpace(toolName)) {
	case "shell", "read_file", "write_file", "command", "repo":
		return true
	default:
		return false
	}
}

// DefaultExecutor routes direct in-process tools without touching sandboxd,
// and lazily provisions a sandboxd seat ONLY when a sandbox tool is invoked.
// RunTurn uses Engine.OffloadAtTokens when non-zero, otherwise this executor's
// OffloadAtTokens. Wrappers must set their own threshold.
type DefaultExecutor struct {
	Sandbox         SandboxManager
	Knowledge       KnowledgeSearcher
	Lessons         LessonOpener
	Memory          MemorySearcher
	Outputs         OutputStore
	OffloadAtTokens int
	HTTP            *HTTPConnectorClient
	Direct          map[string]ToolHandler
}

// DoConnectorHTTP executes an outbound connector HTTP request via e.HTTP,
// forwarding call.IdempotencyKey as the Idempotency-Key header.
func (e DefaultExecutor) DoConnectorHTTP(
	ctx context.Context,
	call ToolCall,
	method string,
	targetURL string,
	allowedHost string,
	body io.Reader,
	credentialRef string,
	headers map[string]string,
) (status int, respBody []byte, digest string, err error) {
	if e.HTTP == nil {
		return 0, nil, "", fmt.Errorf("agentloop: connector http client nil")
	}
	return e.HTTP.Do(ctx, method, targetURL, allowedHost, body, credentialRef, call.IdempotencyKey, headers)
}

// Execute dispatches call to a direct handler or to the sandbox manager.
func (e DefaultExecutor) Execute(ctx context.Context, run *RunState, call ToolCall) (ToolResult, error) {
	if handler, ok := e.Direct[call.Name]; ok && handler != nil {
		return handler(ctx, run, call)
	}
	switch call.Name {
	case toolFindTool:
		return e.execFindTool(run, call)
	case toolRetrieveOutput:
		return e.execRetrieveOutput(ctx, run, call)
	case "save_output":
		return e.execSaveOutput(ctx, run, call)
	case "open_lesson":
		return e.execOpenLesson(ctx, run, call)
	case "search_knowledge":
		return e.execSearchKnowledge(ctx, run, call)
	case "search_memory":
		return e.execSearchMemory(ctx, run, call)
	}

	def, hasDef := run.Catalog.Get(call.Name)
	if IsSandboxTool(call.Name) || (hasDef && def.Category == CategorySandbox) {
		return e.execSandbox(ctx, run, call)
	}
	return ToolResult{Output: fmt.Sprintf("unknown tool %q", call.Name), IsError: true}, fmt.Errorf("agentloop: unknown tool %q", call.Name)
}

func (e DefaultExecutor) execFindTool(run *RunState, call ToolCall) (ToolResult, error) {
	var args struct {
		Query string `json:"query"`
	}
	if err := json.Unmarshal(call.Arguments, &args); err != nil {
		return ToolResult{Output: "invalid arguments", IsError: true}, err
	}
	found := run.Catalog.Find(args.Query)
	raw, err := json.Marshal(found)
	if err != nil {
		return ToolResult{IsError: true}, err
	}
	return ToolResult{Output: string(raw), DiscoveredTools: found}, nil
}

func (e DefaultExecutor) execRetrieveOutput(ctx context.Context, run *RunState, call ToolCall) (ToolResult, error) {
	if e.Outputs == nil {
		return ToolResult{Output: "output store unavailable", IsError: true}, fmt.Errorf("agentloop: output store nil")
	}
	var args struct {
		ID     string          `json:"id"`
		Offset json.RawMessage `json:"offset"`
		Limit  json.RawMessage `json:"limit"`
	}
	if err := json.Unmarshal(call.Arguments, &args); err != nil {
		return ToolResult{Output: "invalid arguments", IsError: true}, err
	}
	offset, err := parsePageArg(args.Offset, 0)
	if err != nil {
		return ToolResult{Output: "invalid arguments: offset must be a non-negative integer", IsError: true}, err
	}
	offloadAt := e.OffloadAtTokens
	if offloadAt <= 0 {
		offloadAt = DefaultOffloadTokens
	}
	maxPageBytes := offloadAt*4 - 128 // reserve room for paging metadata
	if maxPageBytes < 4 {
		maxPageBytes = 4
	}
	limit, err := parsePageArg(args.Limit, maxPageBytes)
	if err != nil || limit == 0 {
		return ToolResult{Output: "invalid arguments: limit must be a positive integer", IsError: true}, fmt.Errorf("agentloop: invalid retrieve_output limit")
	}
	if limit > maxPageBytes {
		limit = maxPageBytes
	}
	if limit < 4 {
		limit = 4
	}
	body, untrusted, err := e.Outputs.RetrieveOutput(ctx, run, args.ID)
	if err != nil {
		return ToolResult{Output: err.Error(), IsError: true}, err
	}
	if len(body) <= limit && offset == 0 {
		return ToolResult{Output: body, Untrusted: untrusted}, nil
	}
	if offset > len(body) {
		return ToolResult{Output: fmt.Sprintf("offset %d exceeds total size %d", offset, len(body)), IsError: true}, nil
	}
	end := len(body)
	if limit < len(body)-offset {
		end = offset + limit
	}
	for offset > 0 && offset < len(body) && body[offset]&0xc0 == 0x80 {
		offset++
	}
	for end > offset && end < len(body) && body[end]&0xc0 == 0x80 {
		end--
	}
	if end == offset && offset < len(body) {
		_, size := utf8.DecodeRuneInString(body[offset:])
		end += size
	}
	page := body[offset:end]
	output := fmt.Sprintf("%s\n[total_bytes=%d next_offset=%d]", page, len(body), end)
	return ToolResult{Output: output, Untrusted: untrusted}, nil
}

func parsePageArg(raw json.RawMessage, defaultValue int) (int, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return defaultValue, nil
	}
	valueText := string(raw)
	if valueText == "" {
		return 0, fmt.Errorf("agentloop: invalid page argument")
	}
	for _, char := range valueText {
		if char < '0' || char > '9' {
			return 0, fmt.Errorf("agentloop: invalid page argument")
		}
	}
	return strconv.Atoi(valueText)
}

func (e DefaultExecutor) execSaveOutput(ctx context.Context, run *RunState, call ToolCall) (ToolResult, error) {
	if e.Outputs == nil {
		return ToolResult{Output: "output store unavailable", IsError: true}, fmt.Errorf("agentloop: output store nil")
	}
	var args struct {
		Title string `json:"title"`
		Body  string `json:"body"`
	}
	if err := json.Unmarshal(call.Arguments, &args); err != nil {
		return ToolResult{Output: "invalid arguments", IsError: true}, err
	}
	id, err := e.Outputs.SaveOutput(ctx, run, args.Title, args.Body, run != nil && run.Exposure.Tainted)
	if err != nil {
		return ToolResult{Output: err.Error(), IsError: true}, err
	}
	return ToolResult{Output: fmt.Sprintf(`{"id":%q}`, id)}, nil
}

func (e DefaultExecutor) execOpenLesson(ctx context.Context, run *RunState, call ToolCall) (ToolResult, error) {
	if e.Lessons == nil {
		return ToolResult{Output: "lesson opener unavailable", IsError: true}, fmt.Errorf("agentloop: lessons nil")
	}
	var args struct {
		LessonID string `json:"lesson_id"`
	}
	if err := json.Unmarshal(call.Arguments, &args); err != nil {
		return ToolResult{Output: "invalid arguments", IsError: true}, err
	}
	agentID := ""
	if run != nil {
		agentID = run.AgentID
	}
	lesson, err := e.Lessons.OpenLesson(ctx, agentID, args.LessonID)
	if err != nil {
		return ToolResult{Output: err.Error(), IsError: true}, err
	}
	raw, err := json.Marshal(lesson)
	if err != nil {
		return ToolResult{IsError: true}, err
	}
	return ToolResult{Output: string(raw)}, nil
}

func (e DefaultExecutor) execSearchKnowledge(ctx context.Context, run *RunState, call ToolCall) (ToolResult, error) {
	if e.Knowledge == nil {
		return ToolResult{Output: "knowledge search unavailable", IsError: true}, fmt.Errorf("agentloop: knowledge nil")
	}
	var q KnowledgeQuery
	dec := json.NewDecoder(bytes.NewReader(call.Arguments))
	// An ignored argument, like the old folder_id, would widen the search.
	dec.DisallowUnknownFields()
	err := dec.Decode(&q)
	if err == nil && !errors.Is(dec.Decode(&struct{}{}), io.EOF) {
		err = errors.New("agentloop: trailing data in tool arguments")
	}
	if err != nil {
		return ToolResult{Output: "invalid arguments", IsError: true}, err
	}
	found, err := e.Knowledge.Search(ctx, run, q)
	if err != nil {
		return ToolResult{Output: err.Error(), IsError: true}, err
	}
	hits := make([]KnowledgeHit, 0, len(found.Hits))
	for _, hit := range found.Hits {
		if hit.Untrusted {
			hit.Title = trustfence.Wrap(trustfence.TagUntrust, "knowledge", hit.Title)
			hit.Body = trustfence.Wrap(trustfence.TagUntrust, "knowledge", hit.Body)
		}
		hits = append(hits, hit)
	}
	found.Hits = hits
	offloadAt := e.OffloadAtTokens
	if offloadAt <= 0 {
		offloadAt = DefaultOffloadTokens
	}
	raw, err := json.Marshal(found)
	// Fewer whole hits beat an offloaded output the model must page through.
	for err == nil && len(found.Hits) > 1 && TokenEstimate(string(raw)) > offloadAt {
		found.Hits = found.Hits[:len(found.Hits)-1]
		raw, err = json.Marshal(found)
	}
	if err != nil {
		return ToolResult{IsError: true}, err
	}
	untrusted := slices.ContainsFunc(found.Hits, func(hit KnowledgeHit) bool { return hit.Untrusted })
	return ToolResult{Output: string(raw), Untrusted: untrusted, Private: true}, nil
}

func (e DefaultExecutor) execSearchMemory(ctx context.Context, run *RunState, call ToolCall) (ToolResult, error) {
	if e.Memory == nil {
		return ToolResult{Output: "memory search unavailable", IsError: true}, fmt.Errorf("agentloop: memory nil")
	}
	var args struct {
		Query string `json:"query"`
	}
	if err := json.Unmarshal(call.Arguments, &args); err != nil {
		return ToolResult{Output: "invalid arguments", IsError: true}, err
	}
	userID := ""
	if run != nil {
		userID = run.UserID
	}
	text, untrusted, private, err := e.Memory.SearchMemory(ctx, userID, args.Query)
	if err != nil {
		return ToolResult{Output: err.Error(), IsError: true}, err
	}
	return ToolResult{Output: text, Untrusted: untrusted, Private: private}, nil
}

func (e DefaultExecutor) execSandbox(ctx context.Context, run *RunState, call ToolCall) (ToolResult, error) {
	if e.Sandbox == nil {
		return ToolResult{Output: "sandbox unavailable", IsError: true}, fmt.Errorf("agentloop: sandbox manager nil")
	}
	// The arguments land in run history, so an input over its cap is refused
	// before any sandboxd call, a create included.
	if msg := oversizedSandboxInput(call); msg != "" {
		return ToolResult{Output: msg, IsError: true}, errors.New(msg)
	}
	if run.SeatID == "" {
		seatID, err := e.Sandbox.EnsureSeat(ctx, run)
		if err != nil {
			return ToolResult{Output: err.Error(), IsError: true}, err
		}
		run.SeatID = seatID
	}
	res, err := e.sandboxCall(ctx, run, call)
	if replacer, ok := e.Sandbox.(SandboxReplacer); ok {
		if seat, note := replacer.Replaced(); seat != "" {
			run.SeatID = seat
			res.Output = note + "\n" + res.Output
		}
	}
	return res, err
}

const (
	// MaxWriteFileContent caps the content of one write_file call, in bytes.
	MaxWriteFileContent = 65536
	// MaxShellCommand caps the command of one shell call, in bytes.
	MaxShellCommand = 32768
)

// oversizedSandboxInput is the error text for a write_file content or a
// shell command over its cap, or "" when the call is within them. Arguments
// that do not parse are left to the call itself.
func oversizedSandboxInput(call ToolCall) string {
	var args struct {
		Command string `json:"command"`
		Content string `json:"content"`
	}
	if json.Unmarshal(call.Arguments, &args) != nil {
		return ""
	}
	switch {
	case call.Name == "write_file" && len(args.Content) > MaxWriteFileContent:
		return fmt.Sprintf("content is too large: at most %d bytes per write_file call", MaxWriteFileContent)
	case call.Name != "read_file" && call.Name != "write_file" && len(args.Command) > MaxShellCommand:
		return fmt.Sprintf("command is too large: at most %d bytes", MaxShellCommand)
	}
	return ""
}

// sandboxCall runs one sandbox tool on run.SeatID. Command output and file
// contents come from inside the sandbox, so they are untrusted.
func (e DefaultExecutor) sandboxCall(ctx context.Context, run *RunState, call ToolCall) (ToolResult, error) {
	switch call.Name {
	case "read_file":
		var args struct {
			Path string `json:"path"`
		}
		if err := json.Unmarshal(call.Arguments, &args); err != nil {
			return ToolResult{Output: "invalid arguments", IsError: true}, err
		}
		data, err := e.Sandbox.ReadFile(ctx, run.SeatID, args.Path)
		if err != nil {
			return ToolResult{Output: err.Error(), IsError: true}, err
		}
		return ToolResult{Output: string(data), Untrusted: true}, nil
	case "write_file":
		var args struct {
			Path    string `json:"path"`
			Content string `json:"content"`
		}
		if err := json.Unmarshal(call.Arguments, &args); err != nil {
			return ToolResult{Output: "invalid arguments", IsError: true}, err
		}
		if err := e.Sandbox.WriteFile(ctx, run.SeatID, args.Path, []byte(args.Content)); err != nil {
			return ToolResult{Output: err.Error(), IsError: true}, err
		}
		return ToolResult{Output: "ok"}, nil
	default: // shell, command, repo
		var args struct {
			Args    []string `json:"args"`
			Command string   `json:"command"`
			Dir     string   `json:"dir"`
			Timeout int      `json:"timeout_seconds"`
		}
		if err := json.Unmarshal(call.Arguments, &args); err != nil {
			return ToolResult{Output: "invalid arguments", IsError: true}, err
		}
		cmdArgs := args.Args
		if len(cmdArgs) == 0 && strings.TrimSpace(args.Command) != "" {
			cmdArgs = []string{"sh", "-c", args.Command}
		}
		var timeout time.Duration
		if args.Timeout > 0 {
			timeout = time.Duration(args.Timeout) * time.Second
		}
		out, err := e.Sandbox.Exec(ctx, run.SeatID, SandboxCommand{
			Args:    cmdArgs,
			Dir:     args.Dir,
			Timeout: timeout,
		})
		if err != nil {
			return ToolResult{Output: err.Error(), IsError: true}, err
		}
		raw, err := json.Marshal(out)
		if err != nil {
			return ToolResult{IsError: true}, err
		}
		return ToolResult{Output: string(raw), Untrusted: true}, nil
	}
}
