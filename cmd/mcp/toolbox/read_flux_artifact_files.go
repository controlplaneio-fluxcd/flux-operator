// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package toolbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/controlplaneio-fluxcd/flux-operator/cmd/mcp/k8s"
	"github.com/controlplaneio-fluxcd/flux-operator/cmd/mcp/toolbox/docindex"
)

// ToolReadFluxArtifactFiles is the name of the read_flux_artifact_files tool.
const ToolReadFluxArtifactFiles = "read_flux_artifact_files"

func init() {
	systemTools[ToolReadFluxArtifactFiles] = systemTool{readOnly: true, inCluster: true, clusterOnly: true}
}

// readFluxArtifactFilesInput defines the parameters for read_flux_artifact_files.
type readFluxArtifactFilesInput struct {
	Kind      string   `json:"kind"                 jsonschema:"Kind of the Flux resource: GitRepository, OCIRepository, Bucket, HelmChart, ExternalArtifact, Kustomization or HelmRelease."`
	Name      string   `json:"name"                 jsonschema:"Name of the resource."`
	Namespace string   `json:"namespace"            jsonschema:"Namespace of the resource."`
	Paths     []string `json:"paths,omitempty"      jsonschema:"File paths or doublestar globs relative to the artifact root (even for a Kustomization), up to 100. Required unless grep is set; omit with grep to search all text files."`
	StartLine *float64 `json:"start_line,omitempty" jsonschema:"1-based first line to return (default 1). Requires a single literal path in paths and no grep."`
	EndLine   *float64 `json:"end_line,omitempty"   jsonschema:"1-based last line to return, inclusive (defaults to end of file). Same restrictions as start_line."`
	Grep      string   `json:"grep,omitempty"       jsonschema:"Case-insensitive RE2 expression matched line by line; returns matching lines with context instead of whole files."`
	Context   *float64 `json:"context,omitempty"    jsonschema:"Context lines before and after each grep match (0-20). Defaults to 2. Requires grep."`
	MaxBytes  *float64 `json:"max_bytes,omitempty"  jsonschema:"Max bytes of content per file (1-32768). Defaults to 32768."`
}

// artifactContentLimit bounds the text returned in a single tool result,
// counted with the indentation of each line and the metadata of each file.
const artifactContentLimit = 32768

// artifactLineIndent is the indentation of a content line in the rendered YAML.
const artifactLineIndent = 6

// artifactFileOverhead approximates the rendered metadata of a file entry.
const artifactFileOverhead = 96

// artifactOmittedLimit bounds the paths listed in omitted; omittedTotal counts the rest.
const artifactOmittedLimit = 100

// artifactPathsLimit bounds the paths of one read.
const artifactPathsLimit = 100

// artifactSuggestedPaths is the number of unmatched paths that get suggestions.
const artifactSuggestedPaths = 5

// artifactReadResult describes the selected files and the limits applied.
type artifactReadResult struct {
	k8s.ArtifactContext `yaml:",inline"`
	FilesSearched       *int               `yaml:"filesSearched,omitempty"`
	FilesMatched        *int               `yaml:"filesMatched,omitempty"`
	Truncated           bool               `yaml:"truncated,omitempty"`
	Omitted             []string           `yaml:"omitted,omitempty"`
	OmittedTotal        int                `yaml:"omittedTotal,omitempty"`
	Files               []artifactReadFile `yaml:"files"`
	Unmatched           []unmatchedPath    `yaml:"unmatched,omitempty"`
}

// unmatchedPath suggests artifact paths for a selection that matched no files.
type unmatchedPath struct {
	Path        string   `yaml:"path"`
	Suggestions []string `yaml:"suggestions,omitempty"`
}

// artifactReadFile reports either file metadata or one form of text content.
type artifactReadFile struct {
	Path      string     `yaml:"path"`
	Size      int64      `yaml:"size"`
	Binary    bool       `yaml:"binary,omitempty"`
	Symlink   bool       `yaml:"symlink,omitempty"`
	Lines     *int       `yaml:"lines,omitempty"`
	StartLine int        `yaml:"startLine,omitempty"`
	EndLine   int        `yaml:"endLine,omitempty"`
	Truncated bool       `yaml:"truncated,omitempty"`
	LastLine  int        `yaml:"lastLine,omitempty"`
	Content   *blockText `yaml:"content,omitempty"`
	Excerpt   *blockText `yaml:"excerpt,omitempty"`
	Matches   *blockText `yaml:"matches,omitempty"`
}

// blockText holds file text that renderArtifactRead writes as a literal block scalar.
type blockText string

// artifactBlockKey matches the placeholder lines that renderArtifactRead
// replaces with literal block scalars.
var artifactBlockKey = regexp.MustCompile(`^( *)(content|excerpt|matches): artifact-block-([0-9a-f]+)-(\d+)$`)

// renderArtifactRead renders the result as YAML with every file payload in a
// literal block scalar. The YAML encoder falls back to a quoted string for text
// with trailing spaces, so the payloads are swapped for placeholders before
// encoding and written as blocks after it.
func renderArtifactRead(result artifactReadResult) (string, error) {
	// The token keeps metadata values from matching a placeholder.
	token := make([]byte, 8)
	if _, err := rand.Read(token); err != nil {
		return "", err
	}
	nonce := hex.EncodeToString(token)
	var blocks []string
	placeholder := func(text *blockText) *blockText {
		if text == nil {
			return nil
		}
		value := blockText(fmt.Sprintf("artifact-block-%s-%d", nonce, len(blocks)))
		blocks = append(blocks, string(*text))
		return &value
	}
	files := make([]artifactReadFile, len(result.Files))
	for i, file := range result.Files {
		file.Content, file.Excerpt, file.Matches = placeholder(file.Content), placeholder(file.Excerpt), placeholder(file.Matches)
		files[i] = file
	}
	result.Files = files
	data, err := marshalOrderedYAML(result)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	for line := range strings.Lines(data) {
		m := artifactBlockKey.FindStringSubmatch(strings.TrimSuffix(line, "\n"))
		index := -1
		if m != nil && m[3] == nonce {
			index, _ = strconv.Atoi(m[4])
		}
		if index < 0 || index >= len(blocks) {
			out.WriteString(line)
			continue
		}
		writeLiteralBlock(&out, m[1], m[2], blocks[index])
	}
	return out.String(), nil
}

// writeLiteralBlock writes key: text as a literal block scalar indented two
// spaces past the key, with the chomping and indentation indicators the text needs.
func writeLiteralBlock(out *strings.Builder, indent, key, text string) {
	if text == "" {
		fmt.Fprintf(out, "%s%s: \"\"\n", indent, key)
		return
	}
	body := strings.TrimRight(text, "\n")
	chomp := "-"
	switch trailing := len(text) - len(body); {
	case trailing == 1 && body != "":
		chomp = ""
	case trailing >= 1:
		chomp = "+"
	}
	// The indentation is detected from the first non-empty line, so text that
	// starts with a space or a tab, or with blank lines holding spaces, needs an indicator.
	indicator := ""
	for line := range strings.Lines(body) {
		line = strings.TrimSuffix(line, "\n")
		if strings.TrimLeft(line, " ") == "" && line != "" {
			indicator = "2"
			break
		}
		if line != "" {
			if line[0] == ' ' || line[0] == '\t' {
				indicator = "2"
			}
			break
		}
	}
	fmt.Fprintf(out, "%s%s: |%s%s\n", indent, key, indicator, chomp)
	for line := range strings.Lines(text) {
		line = strings.TrimSuffix(line, "\n")
		if line == "" {
			out.WriteString("\n")
			continue
		}
		out.WriteString(indent + "  " + line + "\n")
	}
}

// artifactReadOptions holds normalized path patterns, validated limits and a compiled search expression.
type artifactReadOptions struct {
	patterns                      []string
	grep                          *regexp.Regexp
	context, start, end, maxBytes int
	ranged                        bool
}

// options normalizes the path patterns and validates selectors, line ranges and byte limits.
func (input readFluxArtifactFilesInput) options() (artifactReadOptions, error) {
	o := artifactReadOptions{ranged: input.StartLine != nil || input.EndLine != nil}
	if o.ranged && (len(input.Paths) != 1 || strings.ContainsAny(input.Paths[0], "*?[{") || input.Grep != "") {
		return o, errors.New("start_line and end_line need a single file path, not a glob, and no grep")
	}
	if input.Context != nil && input.Grep == "" {
		return o, errors.New("context needs grep")
	}
	if len(input.Paths) == 0 && input.Grep == "" {
		return o, errors.New("paths are required unless grep is set")
	}
	if len(input.Paths) > artifactPathsLimit {
		return o, fmt.Errorf("at most %d paths are allowed", artifactPathsLimit)
	}
	for _, p := range input.Paths {
		pattern := artifactPath(p)
		if !doublestar.ValidatePattern(pattern) {
			return o, fmt.Errorf("invalid pattern %s", p)
		}
		o.patterns = append(o.patterns, pattern)
	}
	var err error
	if input.Grep != "" {
		o.grep, err = regexp.Compile("(?i)" + input.Grep)
		if err != nil {
			return o, fmt.Errorf("invalid grep: %w", err)
		}
	}
	if o.context, err = artifactInteger("context", input.Context, 2, 0, 20); err != nil {
		return o, err
	}
	if o.start, err = artifactInteger("start_line", input.StartLine, 1, 1, math.MaxInt); err != nil {
		return o, err
	}
	if o.end, err = artifactInteger("end_line", input.EndLine, math.MaxInt, 1, math.MaxInt); err != nil {
		return o, err
	}
	if o.start > o.end {
		return o, errors.New("start_line is after end_line")
	}
	o.maxBytes, err = artifactInteger("max_bytes", input.MaxBytes, artifactContentLimit, 1, artifactContentLimit)
	return o, err
}

// keepText reports whether selectFiles can select the file, so that a read
// retains only that text. A grep without paths selects every file.
func (o artifactReadOptions) keepText(name string) bool {
	for _, p := range o.patterns {
		if doublestar.MatchUnvalidated(p, name) {
			return true
		}
	}
	return len(o.patterns) == 0
}

// HandleReadFluxArtifactFiles reads or searches the selected files, retaining only their text.
func (m *Manager) HandleReadFluxArtifactFiles(ctx context.Context, _ *mcp.CallToolRequest, input readFluxArtifactFilesInput) (*mcp.CallToolResult, any, error) {
	if err := CheckScopes(ctx, ToolReadFluxArtifactFiles, m.readOnly); err != nil {
		return NewToolResultError(err.Error())
	}
	opts, err := input.options()
	if err != nil {
		return NewToolResultError(err.Error())
	}
	kind, err := artifactKind(input.Kind, input.Namespace, input.Name)
	if err != nil {
		return NewToolResultError(err.Error())
	}
	ctx, cancel := context.WithTimeout(ctx, m.timeout)
	defer cancel()
	release, err := m.acquireArtifactSlot(ctx)
	if err != nil {
		return NewToolResultError(err.Error())
	}
	defer release()
	a, err := m.loadArtifact(ctx, kind, input.Namespace, input.Name, opts.keepText)
	if err != nil {
		return NewToolResultError(err.Error())
	}
	names, unmatched, err := a.selectFiles(input.Paths)
	if err != nil {
		return NewToolResultError(err.Error())
	}
	result := artifactReadResult{ArtifactContext: a.ArtifactContext, Unmatched: unmatched}
	searched, matched, remaining := 0, 0, artifactContentLimit
	omit := func(name string) {
		result.Truncated = true
		result.OmittedTotal++
		if len(result.Omitted) < artifactOmittedLimit {
			result.Omitted = append(result.Omitted, name)
		}
	}
	for _, name := range names {
		f := a.files[name]
		file := artifactReadFile{Path: name, Size: f.size, Binary: f.binary, Symlink: f.symlink}
		cost := len(name) + artifactFileOverhead
		if f.binary || f.symlink {
			if opts.grep != nil {
				continue
			}
			if cost > remaining && len(result.Files) > 0 {
				omit(name)
				continue
			}
			remaining -= min(cost, remaining)
			result.Files = append(result.Files, file)
			continue
		}
		searched++
		// The first file is cut to fit the response; the files after it are
		// left out whole when they do not fit.
		budget := max(remaining-cost, 0)
		n, cut, err := file.readText(f.text, opts, budget)
		if err != nil {
			return NewToolResultError(fmt.Sprintf("%s: %s: %v", a.Source.Object, name, err))
		}
		if opts.grep != nil && file.Matches == nil {
			continue
		}
		matched++
		if (cut || cost > remaining) && len(result.Files) > 0 {
			omit(name)
			continue
		}
		remaining = max(remaining-cost-n, 0)
		result.Files = append(result.Files, file)
	}
	if opts.grep != nil {
		result.FilesSearched, result.FilesMatched = &searched, &matched
	}
	if result.OmittedTotal <= len(result.Omitted) {
		result.OmittedTotal = 0
	}
	data, err := renderArtifactRead(result)
	if err != nil {
		return NewToolResultErrorFromErr("Failed marshalling data", err)
	}
	return NewToolResultText(data)
}

// selectFiles expands globs relative to the archive root and de-duplicates overlapping selections.
// It matches paths the same way as keepText, which decides the text retained during unpacking.
func (a *artifactArchive) selectFiles(paths []string) ([]string, []unmatchedPath, error) {
	names := slices.Sorted(maps.Keys(a.files))
	if len(paths) == 0 {
		return names, nil, nil
	}
	selected := map[string]bool{}
	var unmatched []unmatchedPath
	var dirs []string
	for _, raw := range paths {
		p := artifactPath(raw)
		if _, ok := a.dirs[p]; ok {
			return nil, nil, fmt.Errorf("%s: %s is a directory; list it with list_flux_artifact_files", a.Source.Object, p)
		}
		found := false
		for _, name := range names {
			if doublestar.MatchUnvalidated(p, name) {
				selected[name], found = true, true
			}
		}
		if !found && len(unmatched) >= artifactSuggestedPaths {
			unmatched = append(unmatched, unmatchedPath{Path: raw})
		} else if !found {
			// A glob with a missing directory prefix can keep its original filename pattern.
			var suggestions []string
			dir := path.Dir(p)
			if strings.ContainsAny(path.Base(p), "*?[{") && dir != "." {
				if dirs == nil {
					dirs = slices.Sorted(maps.Keys(a.dirs))
				}
				for _, candidate := range dirs {
					if strings.HasSuffix(candidate, "/"+dir) {
						suggestions = append(suggestions, path.Join(candidate, path.Base(p)))
						if len(suggestions) == 3 {
							break
						}
					}
				}
			}
			if len(suggestions) == 0 {
				suggestions = docindex.ClosePathMatches(p, names, 3)
			}
			unmatched = append(unmatched, unmatchedPath{Path: raw, Suggestions: suggestions})
		}
	}
	return slices.Sorted(maps.Keys(selected)), unmatched, nil
}

// budgetCut reports whether the response budget, rather than max_bytes, stops a
// file at a line of the given length: max_bytes alone would have kept the line,
// or would have kept a head of the first line that does not fit the budget.
func (o artifactReadOptions) budgetCut(length, written, budget int, first bool) bool {
	if length <= o.maxBytes-written {
		return true
	}
	return first && budget-artifactLineIndent < o.maxBytes
}

// readText formats the requested lines within max_bytes of content and within
// budget bytes of rendered YAML, retaining whole lines when possible. It returns
// the rendered size and whether the budget, not max_bytes, cut the text.
func (f *artifactReadFile) readText(text string, o artifactReadOptions, budget int) (int, bool, error) {
	lines := strings.Count(text, "\n")
	if text != "" && !strings.HasSuffix(text, "\n") {
		lines++
	}
	f.Lines = &lines
	if o.ranged {
		if o.start > lines {
			return 0, false, errors.New("start_line is past the end of the file")
		}
		f.StartLine, f.EndLine = o.start, min(o.end, lines)
	}
	var buf strings.Builder
	last, rendered, cut := 0, 0, false
	// A second cursor locates upcoming matches without buffering an entire file's lines.
	search := text
	searchLine, nextMatch, previousMatch := 0, 0, 0
	for num := 1; text != "" && num <= o.end; num++ {
		line, tail, newline := strings.Cut(text, "\n")
		text = tail
		if num < o.start {
			continue
		}
		prefix := ""
		if o.grep != nil {
			if nextMatch < num {
				for search != "" {
					var candidate string
					candidate, search, _ = strings.Cut(search, "\n")
					searchLine++
					if o.grep.MatchString(candidate) {
						nextMatch = searchLine
						break
					}
				}
			}
			if nextMatch == num {
				previousMatch = num
			}
			before := nextMatch >= num && nextMatch-num <= o.context
			after := previousMatch > 0 && num-previousMatch <= o.context
			if !before && !after {
				if search == "" && nextMatch < num {
					break
				}
				continue
			}
			if last > 0 && last+1 != num {
				prefix = "--\n"
			}
		}
		if o.ranged || o.grep != nil {
			sep := ":\t"
			if o.grep != nil && num != nextMatch {
				sep = "-\t"
			}
			prefix += strconv.Itoa(num) + sep
			newline = true
		}
		length := len(prefix) + len(line)
		if newline {
			length++
		}
		cost := length + artifactLineIndent*(1+strings.Count(prefix, "\n"))
		overBudget := cost > budget-rendered
		if length > o.maxBytes-buf.Len() || overBudget {
			cut = overBudget && o.budgetCut(length, buf.Len(), budget, last == 0)
			f.Truncated = true
			if last == 0 {
				limit := min(o.maxBytes, max(budget-artifactLineIndent, 1))
				head := prefix + line[:min(len(line), limit)]
				head = head[:min(len(head), limit)]
				for !utf8.ValidString(head) {
					head = head[:len(head)-1]
				}
				buf.WriteString(head)
				last = num
			}
			f.LastLine = last
			break
		}
		buf.WriteString(prefix)
		buf.WriteString(line)
		if newline {
			buf.WriteByte('\n')
		}
		rendered += cost
		last = num
	}
	value := blockText(buf.String())
	switch {
	case o.ranged:
		f.Excerpt = &value
		f.EndLine = last
	case o.grep == nil:
		f.Content = &value
	case last > 0:
		f.Matches = &value
	}
	return max(rendered, buf.Len()), cut, nil
}
