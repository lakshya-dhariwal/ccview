package main

import (
	"fmt"
	"sort"
	"strings"
)

// Provider abstracts a session data source (Claude Code, OpenCode, etc.).
type Provider interface {
	Name() string
	Available() bool
	LoadTree() (*TreeData, error)
	LoadConversation(path string) ([]Entry, error)
	SearchSessions(query, projectID string) []SearchResult
}

// SearchResult is a single match from session search.
type SearchResult struct {
	Source      string // provider name
	ProjectName string
	Title       string
	Preview     string
	Path        string // conversation path or session ID
	ModTime     string
	ProjIndex   int // index into provider's tree.Projects
}

func discoverProviders() []Provider {
	var providers []Provider
	claude := &ClaudeProvider{}
	if claude.Available() {
		providers = append(providers, claude)
	}
	opencode := NewOpenCodeProvider()
	if opencode.Available() {
		providers = append(providers, opencode)
	}
	codex := NewCodexProvider()
	if codex.Available() {
		providers = append(providers, codex)
	}
	return providers
}

func mergeProviderTrees(providers []Provider) (*TreeData, error) {
	merged := &TreeData{}
	for _, provider := range providers {
		tree, err := provider.LoadTree()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", provider.Name(), err)
		}
		if tree == nil {
			continue
		}
		if merged.ClaudeDir == "" {
			merged.ClaudeDir = tree.ClaudeDir
		}
		if merged.GlobalClaudeMD == "" {
			merged.GlobalClaudeMD = tree.GlobalClaudeMD
		}
		merged.Plans = append(merged.Plans, tree.Plans...)
		merged.Projects = append(merged.Projects, tree.Projects...)
		merged.Stats.TotalProjects += tree.Stats.TotalProjects
		merged.Stats.TotalConversations += tree.Stats.TotalConversations
		merged.Stats.TotalMessages += tree.Stats.TotalMessages
		merged.Stats.TotalTokens += tree.Stats.TotalTokens
	}
	sort.Slice(merged.Projects, func(i, j int) bool {
		return merged.Projects[i].LastActive > merged.Projects[j].LastActive
	})
	return merged, nil
}

func providerForSource(providers []Provider, source string) Provider {
	source = strings.ToLower(source)
	for _, provider := range providers {
		if providerSourceKey(provider) == source {
			return provider
		}
	}
	return nil
}

func providerSourceKey(provider Provider) string {
	switch provider.(type) {
	case *ClaudeProvider:
		return "claude"
	case *OpenCodeProvider:
		return "opencode"
	case *CodexProvider:
		return "codex"
	default:
		return strings.ToLower(strings.ReplaceAll(provider.Name(), " ", ""))
	}
}
