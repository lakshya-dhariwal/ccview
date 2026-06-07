package main

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// CodexProvider loads sessions from Codex CLI's ~/.codex/ directory.
type CodexProvider struct {
	codexDir    string
	sessionsDir string
	shellDir    string
	indexPath   string
	statePath   string
}

func NewCodexProvider() *CodexProvider {
	home, _ := os.UserHomeDir()
	codexDir := filepath.Join(home, ".codex")
	return &CodexProvider{
		codexDir:    codexDir,
		sessionsDir: filepath.Join(codexDir, "sessions"),
		shellDir:    filepath.Join(codexDir, "shell_snapshots"),
		indexPath:   filepath.Join(codexDir, "session_index.jsonl"),
		statePath:   latestCodexStatePath(codexDir),
	}
}

func (p *CodexProvider) Name() string { return "Codex" }

func (p *CodexProvider) Available() bool {
	return dirExists(p.sessionsDir)
}

func latestCodexStatePath(codexDir string) string {
	matches, err := filepath.Glob(filepath.Join(codexDir, "state_*.sqlite"))
	if err != nil || len(matches) == 0 {
		return filepath.Join(codexDir, "state_5.sqlite")
	}
	sort.Slice(matches, func(i, j int) bool {
		iInfo, iErr := os.Stat(matches[i])
		jInfo, jErr := os.Stat(matches[j])
		if iErr == nil && jErr == nil && !iInfo.ModTime().Equal(jInfo.ModTime()) {
			return iInfo.ModTime().After(jInfo.ModTime())
		}
		return matches[i] > matches[j]
	})
	return matches[0]
}

func (p *CodexProvider) LoadTree() (*TreeData, error) {
	titles := p.loadSessionTitles()
	threads, spawnEdges := p.loadThreadMetadata()
	shellSnapshots := p.loadShellSnapshots()
	childSessionIDs := map[string]bool{}
	for _, edge := range spawnEdges {
		childSessionIDs[edge.ChildThreadID] = true
	}
	projects := map[string]*TreeProject{}

	err := filepath.WalkDir(p.sessionsDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".jsonl") {
			return nil
		}

		meta := p.scanSessionMeta(path)
		if meta.SessionID == "" {
			meta.SessionID = codexSessionIDFromPath(path)
		}
		if meta.SessionID == "" && meta.MsgCount == 0 {
			return nil
		}
		thread, hasThread := threads[meta.SessionID]
		if hasThread {
			if thread.Title != "" {
				meta.Title = thread.Title
			}
			if thread.UpdatedAt != "" {
				meta.UpdatedAt = thread.UpdatedAt
			}
			if thread.CWD != "" {
				meta.CWD = thread.CWD
			}
			if thread.CLIVersion != "" {
				meta.Version = thread.CLIVersion
			}
			if thread.Preview != "" && meta.Preview == "" {
				meta.Preview = thread.Preview
			}
		}

		if meta.Title == "" {
			if title, ok := titles[meta.SessionID]; ok && title.Title != "" {
				meta.Title = title.Title
				if title.UpdatedAt != "" && meta.UpdatedAt == "" {
					meta.UpdatedAt = title.UpdatedAt
				}
			}
		} else if title, ok := titles[meta.SessionID]; ok && title.UpdatedAt != "" && meta.UpdatedAt == "" {
			meta.UpdatedAt = title.UpdatedAt
		}
		if meta.Title == "" {
			meta.Title = meta.Preview
		}
		if meta.Title == "" {
			meta.Title = meta.SessionID
		}

		cwd := meta.CWD
		if cwd == "" {
			cwd = "(unknown)"
		}
		proj := projects[cwd]
		if proj == nil {
			proj = &TreeProject{
				DisplayName: shortenPath(cwd),
				DirName:     cwd,
				DirPath:     cwd,
				Source:      "codex",
			}
			projects[cwd] = proj
		}

		modTime := meta.UpdatedAt
		if modTime == "" {
			modTime = meta.LastTimestamp
		}
		if modTime == "" {
			if info, statErr := os.Stat(path); statErr == nil {
				modTime = info.ModTime().Format(time.RFC3339)
			}
		}

		conv := TreeConversation{
			SessionID:      meta.SessionID,
			Path:           path,
			ModTime:        modTime,
			Title:          truncateCodexText(meta.Title, 80),
			Preview:        truncateCodexText(meta.Preview, 100),
			MsgCount:       meta.MsgCount,
			CWD:            meta.CWD,
			Version:        meta.Version,
			Slug:           meta.Originator,
			ShellSnapshots: shellSnapshots[meta.SessionID],
			FileEditCount:  meta.FileEditCount,
			ToolResults:    meta.ToolResults,
			Source:         "codex",
		}
		if hasThread {
			conv.TokenCount = thread.TokensUsed
			conv.Model = thread.Model
			conv.Reasoning = thread.ReasoningEffort
			conv.GitBranch = thread.GitBranch
			conv.Slug = thread.SourceLabel()
		}
		proj.Conversations = append(proj.Conversations, conv)

		return nil
	})
	if err != nil {
		return nil, err
	}

	var tree TreeData
	childAgents := buildCodexSubAgents(threads, spawnEdges)
	for _, proj := range projects {
		var conversations []TreeConversation
		for _, conv := range proj.Conversations {
			if agents := childAgents[conv.SessionID]; len(agents) > 0 {
				conv.SubAgents = agents
			}
			if childSessionIDs[conv.SessionID] {
				continue
			}
			conversations = append(conversations, conv)
			proj.ConvCount++
			proj.MsgCount += conv.MsgCount
			proj.TokenCount += conv.TokenCount
			if proj.LastActive == "" || conv.ModTime > proj.LastActive {
				proj.LastActive = conv.ModTime
			}
		}
		proj.Conversations = conversations
		sort.Slice(proj.Conversations, func(i, j int) bool {
			return proj.Conversations[i].ModTime > proj.Conversations[j].ModTime
		})
		if len(proj.Conversations) == 0 {
			continue
		}
		tree.Projects = append(tree.Projects, *proj)
	}
	sort.Slice(tree.Projects, func(i, j int) bool {
		return tree.Projects[i].LastActive > tree.Projects[j].LastActive
	})
	for _, proj := range tree.Projects {
		tree.Stats.TotalProjects++
		tree.Stats.TotalConversations += proj.ConvCount
		tree.Stats.TotalMessages += proj.MsgCount
		tree.Stats.TotalTokens += proj.TokenCount
	}

	return &tree, nil
}

func (p *CodexProvider) LoadConversation(path string) ([]Entry, error) {
	return p.parseSession(path)
}

func (p *CodexProvider) SearchSessions(query, projectID string) []SearchResult {
	tree, err := p.LoadTree()
	if err != nil || tree == nil {
		return nil
	}
	q := strings.ToLower(query)
	var results []SearchResult
	for i, proj := range tree.Projects {
		if projectID != "" && proj.DirName != projectID {
			continue
		}
		for _, conv := range proj.Conversations {
			if strings.Contains(strings.ToLower(conv.Title), q) ||
				strings.Contains(strings.ToLower(conv.Preview), q) ||
				strings.Contains(strings.ToLower(conv.SessionID), q) ||
				strings.Contains(strings.ToLower(proj.DisplayName), q) {
				results = append(results, SearchResult{
					Source:      "codex",
					ProjectName: proj.DisplayName,
					Title:       conv.Title,
					Preview:     conv.Preview,
					Path:        conv.Path,
					ModTime:     conv.ModTime,
					ProjIndex:   i,
				})
			}
		}
	}
	return results
}

type codexSessionTitle struct {
	Title     string
	UpdatedAt string
}

func (p *CodexProvider) loadSessionTitles() map[string]codexSessionTitle {
	titles := map[string]codexSessionTitle{}
	f, err := os.Open(p.indexPath)
	if err != nil {
		return titles
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0), 1024*1024)
	for scanner.Scan() {
		var entry struct {
			ID         string `json:"id"`
			ThreadName string `json:"thread_name"`
			UpdatedAt  string `json:"updated_at"`
		}
		if json.Unmarshal(scanner.Bytes(), &entry) != nil || entry.ID == "" {
			continue
		}
		titles[entry.ID] = codexSessionTitle{Title: entry.ThreadName, UpdatedAt: entry.UpdatedAt}
	}
	return titles
}

type codexThreadMetadata struct {
	ID              string
	RolloutPath     string
	CWD             string
	Title           string
	Preview         string
	Source          string
	ModelProvider   string
	Model           string
	ReasoningEffort string
	CLIVersion      string
	GitBranch       string
	AgentNickname   string
	AgentRole       string
	UpdatedAt       string
	TokensUsed      int64
}

func (t codexThreadMetadata) SourceLabel() string {
	if t.AgentNickname != "" {
		if t.AgentRole != "" {
			return "subagent: " + t.AgentNickname + " (" + t.AgentRole + ")"
		}
		return "subagent: " + t.AgentNickname
	}
	if strings.HasPrefix(t.Source, "{") {
		var parsed struct {
			Subagent struct {
				ThreadSpawn struct {
					AgentNickname string `json:"agent_nickname"`
					AgentRole     string `json:"agent_role"`
				} `json:"thread_spawn"`
			} `json:"subagent"`
		}
		if json.Unmarshal([]byte(t.Source), &parsed) == nil && parsed.Subagent.ThreadSpawn.AgentNickname != "" {
			if parsed.Subagent.ThreadSpawn.AgentRole != "" {
				return "subagent: " + parsed.Subagent.ThreadSpawn.AgentNickname + " (" + parsed.Subagent.ThreadSpawn.AgentRole + ")"
			}
			return "subagent: " + parsed.Subagent.ThreadSpawn.AgentNickname
		}
	}
	if t.Source != "" {
		return t.Source
	}
	return "codex"
}

type codexSpawnEdge struct {
	ParentThreadID string
	ChildThreadID  string
	Status         string
}

func (p *CodexProvider) loadThreadMetadata() (map[string]codexThreadMetadata, []codexSpawnEdge) {
	threads := map[string]codexThreadMetadata{}
	if !fileExists(p.statePath) {
		return threads, nil
	}
	db, err := sql.Open("sqlite", p.statePath+"?mode=ro&_journal_mode=WAL")
	if err != nil {
		return threads, nil
	}
	defer db.Close()

	rows, err := db.Query(`
		SELECT id, rollout_path, cwd, title, preview, source, model_provider, model,
		       reasoning_effort, cli_version, git_branch, agent_nickname, agent_role,
		       updated_at_ms, tokens_used
		FROM threads
	`)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var t codexThreadMetadata
			var updatedAt sql.NullInt64
			var tokensUsed sql.NullInt64
			var rolloutPath, cwd, title, preview, source, modelProvider, model sql.NullString
			var effort, cliVersion, gitBranch, nickname, role sql.NullString
			if rows.Scan(&t.ID, &rolloutPath, &cwd, &title, &preview, &source, &modelProvider, &model,
				&effort, &cliVersion, &gitBranch, &nickname, &role, &updatedAt, &tokensUsed) != nil {
				continue
			}
			t.RolloutPath = rolloutPath.String
			t.CWD = cwd.String
			t.Title = title.String
			t.Preview = preview.String
			t.Source = source.String
			t.ModelProvider = modelProvider.String
			t.Model = model.String
			t.ReasoningEffort = effort.String
			t.CLIVersion = cliVersion.String
			t.GitBranch = gitBranch.String
			t.AgentNickname = nickname.String
			t.AgentRole = role.String
			if updatedAt.Valid && updatedAt.Int64 > 0 {
				t.UpdatedAt = time.UnixMilli(updatedAt.Int64).Format(time.RFC3339)
			}
			if tokensUsed.Valid {
				t.TokensUsed = tokensUsed.Int64
			}
			threads[t.ID] = t
		}
	}

	var edges []codexSpawnEdge
	edgeRows, err := db.Query(`SELECT parent_thread_id, child_thread_id, status FROM thread_spawn_edges`)
	if err == nil {
		defer edgeRows.Close()
		for edgeRows.Next() {
			var edge codexSpawnEdge
			if edgeRows.Scan(&edge.ParentThreadID, &edge.ChildThreadID, &edge.Status) == nil {
				edges = append(edges, edge)
			}
		}
	}

	return threads, edges
}

func (p *CodexProvider) loadShellSnapshots() map[string][]TreeFileRef {
	snapshots := map[string][]TreeFileRef{}
	entries, err := os.ReadDir(p.shellDir)
	if err != nil {
		return snapshots
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sh") {
			continue
		}
		name := entry.Name()
		threadID, _, ok := strings.Cut(name, ".")
		if !ok || threadID == "" {
			continue
		}
		path := filepath.Join(p.shellDir, name)
		displayName := "shell snapshot"
		if info, statErr := entry.Info(); statErr == nil {
			displayName = "shell " + info.ModTime().Format("Jan 2 15:04")
		}
		snapshots[threadID] = append(snapshots[threadID], TreeFileRef{Name: displayName, Path: path})
	}
	for threadID := range snapshots {
		sort.Slice(snapshots[threadID], func(i, j int) bool {
			return snapshots[threadID][i].Name > snapshots[threadID][j].Name
		})
	}
	return snapshots
}

func buildCodexSubAgents(threads map[string]codexThreadMetadata, edges []codexSpawnEdge) map[string][]TreeSubAgent {
	agentsByParent := map[string][]TreeSubAgent{}
	for _, edge := range edges {
		child, ok := threads[edge.ChildThreadID]
		if !ok || child.RolloutPath == "" {
			continue
		}
		name := child.AgentNickname
		if name == "" {
			name = edge.ChildThreadID
		}
		desc := child.Title
		if desc == "" {
			desc = child.Preview
		}
		if desc == "" {
			desc = name
		}
		if len(desc) > 60 {
			desc = desc[:57] + "..."
		}
		agentType := child.AgentRole
		if agentType == "" {
			agentType = "agent"
		}
		agentsByParent[edge.ParentThreadID] = append(agentsByParent[edge.ParentThreadID], TreeSubAgent{
			Name:        name,
			AgentType:   agentType,
			Description: desc,
			Path:        child.RolloutPath,
			ModTime:     child.UpdatedAt,
		})
	}
	for parent := range agentsByParent {
		sort.Slice(agentsByParent[parent], func(i, j int) bool {
			return agentsByParent[parent][i].ModTime > agentsByParent[parent][j].ModTime
		})
	}
	return agentsByParent
}

type codexSessionMeta struct {
	SessionID     string
	Title         string
	Preview       string
	MsgCount      int
	CWD           string
	Version       string
	Originator    string
	LastTimestamp string
	UpdatedAt     string
	FileEditCount int
	ToolResults   int
}

func (p *CodexProvider) scanSessionMeta(path string) codexSessionMeta {
	f, err := os.Open(path)
	if err != nil {
		return codexSessionMeta{}
	}
	defer f.Close()

	var meta codexSessionMeta
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0), 32*1024*1024)
	for scanner.Scan() {
		var record codexRecord
		if json.Unmarshal(scanner.Bytes(), &record) != nil {
			continue
		}
		if record.Timestamp != "" {
			meta.LastTimestamp = record.Timestamp
		}

		switch record.Type {
		case "session_meta":
			var payload codexSessionMetaPayload
			if json.Unmarshal(record.Payload, &payload) == nil {
				meta.SessionID = payload.ID
				meta.CWD = payload.CWD
				meta.Version = payload.CLIVersion
				meta.Originator = payload.Originator
				if payload.Timestamp != "" && meta.LastTimestamp == "" {
					meta.LastTimestamp = payload.Timestamp
				}
			}
		case "response_item":
			var item codexResponseItem
			if json.Unmarshal(record.Payload, &item) != nil {
				continue
			}
			switch item.Type {
			case "message":
				if item.Role != "user" && item.Role != "assistant" {
					continue
				}
				text := codexContentText(item.Content)
				if item.Role == "user" && isCodexEnvironmentContext(text) {
					continue
				}
				if strings.TrimSpace(text) == "" {
					continue
				}
				meta.MsgCount++
				if meta.Preview == "" && item.Role == "user" {
					meta.Preview = compactCodexText(text)
				}
			case "function_call_output", "custom_tool_call_output":
				meta.ToolResults++
			case "web_search_call", "image_generation_call", "custom_tool_call":
				meta.ToolResults++
			}
		case "event_msg":
			var event struct {
				Type    string                          `json:"type"`
				Changes map[string]codexPatchChangeStub `json:"changes"`
			}
			if json.Unmarshal(record.Payload, &event) == nil && event.Type == "patch_apply_end" {
				meta.FileEditCount += len(event.Changes)
			}
		}
	}

	return meta
}

func (p *CodexProvider) parseSession(path string) ([]Entry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var entries []Entry
	var sessionMeta codexSessionMetaPayload
	var lastAssistant *Entry
	var pendingThinking []string
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0), 32*1024*1024)
	for scanner.Scan() {
		var record codexRecord
		if json.Unmarshal(scanner.Bytes(), &record) != nil {
			continue
		}

		switch record.Type {
		case "session_meta":
			_ = json.Unmarshal(record.Payload, &sessionMeta)

		case "turn_context":
			var turnContext struct {
				Model string `json:"model"`
			}
			if json.Unmarshal(record.Payload, &turnContext) == nil && turnContext.Model != "" {
				sessionMeta.Model = turnContext.Model
			}

		case "response_item":
			var item codexResponseItem
			if json.Unmarshal(record.Payload, &item) != nil {
				continue
			}
			switch item.Type {
			case "message":
				if item.Role != "user" && item.Role != "assistant" {
					continue
				}
				blocks := codexMessageBlocks(item.Content)
				if len(blocks) == 0 {
					continue
				}
				if item.Role == "user" && isCodexEnvironmentContext(blocksToText(blocks)) {
					continue
				}
				entry := codexEntry(item.Role, record.Timestamp, sessionMeta, blocks)
				if item.Role == "assistant" {
					entry.Parsed.Model = sessionMeta.Model
					if len(pendingThinking) > 0 {
						blocks := getContentBlocks(entry.Parsed)
						thinking := strings.Join(pendingThinking, "\n\n")
						blocks = append([]ContentBlock{{Type: "thinking", Thinking: thinking}}, blocks...)
						contentJSON, _ := json.Marshal(blocks)
						entry.Parsed.Content = contentJSON
						pendingThinking = nil
					}
					lastAssistant = &entry
				} else {
					lastAssistant = nil
				}
				entries = append(entries, entry)
				if item.Role == "assistant" {
					lastAssistant = &entries[len(entries)-1]
				}

			case "reasoning":
				thinking := codexReasoningText(item.Summary)
				if thinking == "" {
					continue
				}
				if lastAssistant == nil || lastAssistant.Parsed == nil {
					pendingThinking = append(pendingThinking, thinking)
					continue
				}
				blocks := getContentBlocks(lastAssistant.Parsed)
				blocks = append([]ContentBlock{{Type: "thinking", Thinking: thinking}}, blocks...)
				contentJSON, _ := json.Marshal(blocks)
				lastAssistant.Parsed.Content = contentJSON

			case "function_call", "custom_tool_call":
				appendCodexToolBlock(lastAssistant, item)

			case "web_search_call":
				item.Name = "WebSearch"
				item.Arguments = string(codexWebSearchInput(item.Action))
				appendCodexToolBlock(lastAssistant, item)

			case "image_generation_call":
				item.Name = "ImageGeneration"
				item.CallID = item.ID
				item.Arguments = string(codexImageInput(item.RevisedPrompt, item.Status))
				appendCodexToolBlock(lastAssistant, item)

			case "function_call_output", "custom_tool_call_output":
				blocks := []ContentBlock{{Type: "tool_result", ToolUseID: item.CallID}}
				entries = append(entries, codexEntry("user", record.Timestamp, sessionMeta, blocks))
				lastAssistant = nil
			}

		case "event_msg":
			var event codexEventMessage
			if json.Unmarshal(record.Payload, &event) != nil {
				continue
			}
			if event.Type == "token_count" && event.Info != nil {
				usage := &Usage{
					InputTokens:          event.Info.LastTokenUsage.InputTokens,
					OutputTokens:         event.Info.LastTokenUsage.OutputTokens,
					CacheReadInputTokens: event.Info.LastTokenUsage.CachedInputTokens,
				}
				if lastAssistant != nil && lastAssistant.Parsed != nil {
					lastAssistant.Parsed.Usage = usage
				} else {
					attachUsageToLastAssistant(entries, usage)
				}
			}
		}
	}

	return entries, scanner.Err()
}

func codexEntry(role, timestamp string, meta codexSessionMetaPayload, blocks []ContentBlock) Entry {
	contentJSON, _ := json.Marshal(blocks)
	pm := &ParsedMessage{Role: role, Content: contentJSON}
	return Entry{
		Type:      role,
		Timestamp: timestamp,
		SessionID: meta.ID,
		CWD:       meta.CWD,
		Version:   meta.CLIVersion,
		Parsed:    pm,
	}
}

func attachUsageToLastAssistant(entries []Entry, usage *Usage) {
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Type == "assistant" && entries[i].Parsed != nil {
			entries[i].Parsed.Usage = usage
			return
		}
	}
}

func appendCodexToolBlock(lastAssistant *Entry, item codexResponseItem) {
	if lastAssistant == nil || lastAssistant.Parsed == nil {
		return
	}
	input := item.Arguments
	if input == "" {
		input = item.Input
	}
	name := item.Name
	if name == "" {
		name = item.Type
	}
	blocks := getContentBlocks(lastAssistant.Parsed)
	blocks = append(blocks, ContentBlock{
		Type:  "tool_use",
		Name:  capitalizeToolName(name),
		ID:    item.CallID,
		Input: codexRawJSON(input),
	})
	contentJSON, _ := json.Marshal(blocks)
	lastAssistant.Parsed.Content = contentJSON
}

func codexWebSearchInput(action json.RawMessage) json.RawMessage {
	if len(action) > 0 && json.Valid(action) {
		return action
	}
	fallback, _ := json.Marshal(map[string]string{"type": "web_search"})
	return fallback
}

func codexImageInput(prompt, status string) json.RawMessage {
	fallback, _ := json.Marshal(map[string]string{"prompt": prompt, "status": status})
	return fallback
}

type codexRecord struct {
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

type codexSessionMetaPayload struct {
	ID            string `json:"id"`
	Timestamp     string `json:"timestamp"`
	CWD           string `json:"cwd"`
	Originator    string `json:"originator"`
	CLIVersion    string `json:"cli_version"`
	ModelProvider string `json:"model_provider"`
	Model         string `json:"model"`
}

type codexResponseItem struct {
	Type          string             `json:"type"`
	Role          string             `json:"role"`
	Content       []codexContentPart `json:"content"`
	Phase         string             `json:"phase"`
	Summary       []codexSummaryPart `json:"summary"`
	Name          string             `json:"name"`
	Arguments     string             `json:"arguments"`
	Input         string             `json:"input"`
	CallID        string             `json:"call_id"`
	ID            string             `json:"id"`
	Output        string             `json:"output"`
	Status        string             `json:"status"`
	Action        json.RawMessage    `json:"action"`
	RevisedPrompt string             `json:"revised_prompt"`
}

type codexContentPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type codexSummaryPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type codexEventMessage struct {
	Type string `json:"type"`
	Info *struct {
		LastTokenUsage struct {
			InputTokens       int `json:"input_tokens"`
			CachedInputTokens int `json:"cached_input_tokens"`
			OutputTokens      int `json:"output_tokens"`
		} `json:"last_token_usage"`
	} `json:"info"`
}

type codexPatchChangeStub struct {
	Type string `json:"type"`
}

func codexMessageBlocks(parts []codexContentPart) []ContentBlock {
	var blocks []ContentBlock
	for _, part := range parts {
		if part.Text == "" {
			continue
		}
		blocks = append(blocks, ContentBlock{Type: "text", Text: part.Text})
	}
	return blocks
}

func codexContentText(parts []codexContentPart) string {
	var texts []string
	for _, part := range parts {
		if part.Text != "" {
			texts = append(texts, part.Text)
		}
	}
	return strings.Join(texts, "\n")
}

func blocksToText(blocks []ContentBlock) string {
	var texts []string
	for _, block := range blocks {
		if block.Text != "" {
			texts = append(texts, block.Text)
		}
	}
	return strings.Join(texts, "\n")
}

func codexReasoningText(summary []codexSummaryPart) string {
	var texts []string
	for _, part := range summary {
		if part.Text != "" {
			texts = append(texts, part.Text)
		}
	}
	return strings.Join(texts, "\n\n")
}

func codexRawJSON(s string) json.RawMessage {
	trimmed := strings.TrimSpace(s)
	if trimmed != "" && json.Valid([]byte(trimmed)) {
		return json.RawMessage(trimmed)
	}
	fallback, _ := json.Marshal(map[string]string{"arguments": s})
	return fallback
}

func compactCodexText(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.Join(strings.Fields(s), " ")
}

func truncateCodexText(s string, maxLen int) string {
	s = compactCodexText(s)
	if maxLen > 3 && len(s) > maxLen {
		return s[:maxLen-3] + "..."
	}
	return s
}

func isCodexEnvironmentContext(s string) bool {
	trimmed := strings.TrimSpace(s)
	return strings.HasPrefix(trimmed, "<environment_context>")
}

func codexSessionIDFromPath(path string) string {
	base := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	parts := strings.Split(base, "-")
	if len(parts) >= 7 {
		return strings.Join(parts[len(parts)-5:], "-")
	}
	if strings.HasPrefix(base, "rollout-") {
		return strings.TrimPrefix(base, "rollout-")
	}
	return base
}

func isCodexSessionFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0), 1024*1024)
	if !scanner.Scan() {
		return false
	}
	var record codexRecord
	if json.Unmarshal(scanner.Bytes(), &record) != nil {
		return false
	}
	return record.Type == "session_meta" && len(record.Payload) > 0
}
