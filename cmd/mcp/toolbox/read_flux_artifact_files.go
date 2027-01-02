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
	StartLine *float64 `json:"start_line,omitempty" jsonschema:"1-based first line to return or search (default 1). Requires a single literal path in paths."`
	EndLine   *float64 `json:"end_line,omitempty"   jsonschema:"1-based last line to return or search, inclusive (defaults to end of file). Same restriction as start_line."`
	Grep      string   `json:"grep,omitempty"       jsonschema:"Case-insensitive RE2 expression matched line by line; returns matching lines with context instead of whole files."`
	Context   *float64 `json:"context,omitempty"    jsonschema:"Context lines before and after each grep match (0-20). Defaults to 2. Requires grep."`
	Count     bool     `json:"count,omitempty"      jsonschema:"Return the number of matching lines per file instead of the lines. Requires grep; not with context."`
	MaxBytes  *float64 `json:"max_bytes,omitempty"  jsonschema:"Max bytes of content per file (1-32768). Defaults to 32768."`
}

// artifactContentLimit bounds the text returned in a single tool result,
// counted with the indentation of each line and the metadata of each file.
const artifactContentLimit = 32768

// artifactLineIndent is the indentation of a content line in the rendered YAML.
const artifactLineIndent = 6

// artifactFileOverhead approximates the rendered metadata of a file entry,
// including the match count of a search entry.
const artifactFileOverhead = 96

// artifactNextStartLineOverhead is the rendered size of the nextStartLine of a
// cut file, which artifactFileOverhead leaves out, with the most digits that a
// line number of an artifact can have.
const artifactNextStartLineOverhead = len("    nextStartLine: 100000000\n")

// artifactMatchLinesReturnedOverhead is the rendered size of the matchLinesReturned
// of a cut search entry, sized as artifactNextStartLineOverhead.
const artifactMatchLinesReturnedOverhead = len("    matchLinesReturned: 100000000\n")

// artifactCountOverhead approximates the rendered metadata of a file entry
// that has a count of matching lines and no text.
const artifactCountOverhead = 80

// artifactScanLines is the number of lines scanned between two checks of the call's context.
const artifactScanLines = 4096

// globChars are the characters that make a path a glob.
const globChars = "*?[{"

// errArtifactRange rejects a line range over anything but a single file.
var errArtifactRange = errors.New("start_line and end_line need a single file path, not a glob: to continue a cut search, set paths to the path of the cut file")

// errArtifactPattern rejects a path that is neither the name of a file nor a valid glob.
var errArtifactPattern = errors.New("invalid pattern")

// artifactOmittedLimit bounds the paths listed in omitted; omittedTotal counts the rest.
const artifactOmittedLimit = 100

// artifactPathsLimit bounds the paths of one read.
const artifactPathsLimit = 100

// artifactSuggestedPaths is the number of unmatched paths that get suggestions.
const artifactSuggestedPaths = 5

// artifactReadResult describes the selected files and the limits applied.
// MatchLines sums the matching lines of every file, the omitted ones included.
type artifactReadResult struct {
	k8s.ArtifactContext `yaml:",inline"`
	FilesSearched       *int               `yaml:"filesSearched,omitempty"`
	FilesMatched        *int               `yaml:"filesMatched,omitempty"`
	MatchLines          *int               `yaml:"matchLines,omitempty"`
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
// MatchLines counts the matching lines in the searched lines, and
// MatchLinesReturned the ones that a truncated search returns whole.
// NextStartLine is set on a truncated file with more left to return.
type artifactReadFile struct {
	Path               string     `yaml:"path"`
	Size               int64      `yaml:"size"`
	Binary             bool       `yaml:"binary,omitempty"`
	Symlink            bool       `yaml:"symlink,omitempty"`
	Lines              *int       `yaml:"lines,omitempty"`
	StartLine          int        `yaml:"startLine,omitempty"`
	EndLine            int        `yaml:"endLine,omitempty"`
	MatchLines         int        `yaml:"matchLines,omitempty"`
	MatchLinesReturned *int       `yaml:"matchLinesReturned,omitempty"`
	Truncated          bool       `yaml:"truncated,omitempty"`
	LastLine           int        `yaml:"lastLine,omitempty"`
	NextStartLine      int        `yaml:"nextStartLine,omitempty"`
	Content            *blockText `yaml:"content,omitempty"`
	Excerpt            *blockText `yaml:"excerpt,omitempty"`
	Matches            *blockText `yaml:"matches,omitempty"`
}

// cutOverhead approximates the rendered size of the fields that only a cut file has
// and that artifactFileOverhead leaves out.
func (f *artifactReadFile) cutOverhead() int {
	extra := 0
	if f.NextStartLine > 0 {
		extra += artifactNextStartLineOverhead
	}
	if f.MatchLinesReturned != nil {
		extra += artifactMatchLinesReturnedOverhead
	}
	return extra
}

// blockText holds text that artifactBlocks writes as a literal block scalar.
type blockText string

// artifactBlockKey matches the placeholder lines that artifactBlocks
// replaces with literal block scalars.
var artifactBlockKey = regexp.MustCompile(`^( *)(content|excerpt|matches|rows): artifact-block-([0-9a-f]+)-(\d+)$`)

// artifactBlocks renders a result as YAML with its text payloads in literal block
// scalars. The YAML encoder falls back to a quoted string for text with trailing
// spaces, so the payloads are swapped for placeholders before encoding and
// written as blocks after it.
type artifactBlocks struct {
	nonce string
	texts []string
}

// newArtifactBlocks returns the blocks of one result. The random token keeps
// metadata values from matching a placeholder.
func newArtifactBlocks() (*artifactBlocks, error) {
	token := make([]byte, 8)
	if _, err := rand.Read(token); err != nil {
		return nil, err
	}
	return &artifactBlocks{nonce: hex.EncodeToString(token)}, nil
}

// placeholder keeps the text for render and returns the value that stands for it.
func (b *artifactBlocks) placeholder(text *blockText) *blockText {
	if text == nil {
		return nil
	}
	value := blockText(fmt.Sprintf("artifact-block-%s-%d", b.nonce, len(b.texts)))
	b.texts = append(b.texts, string(*text))
	return &value
}

// render encodes the result and replaces its placeholders with the texts they stand for.
func (b *artifactBlocks) render(result any) (string, error) {
	data, err := marshalOrderedYAML(result)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	for line := range strings.Lines(data) {
		m := artifactBlockKey.FindStringSubmatch(strings.TrimSuffix(line, "\n"))
		index := -1
		if m != nil && m[3] == b.nonce {
			index, _ = strconv.Atoi(m[4])
		}
		if index < 0 || index >= len(b.texts) {
			out.WriteString(line)
			continue
		}
		writeLiteralBlock(&out, m[1], m[2], b.texts[index])
	}
	return out.String(), nil
}

// renderArtifactRead renders the result as YAML with every file payload in a
// literal block scalar.
func renderArtifactRead(result artifactReadResult) (string, error) {
	blocks, err := newArtifactBlocks()
	if err != nil {
		return "", err
	}
	files := make([]artifactReadFile, len(result.Files))
	for i, file := range result.Files {
		file.Content, file.Excerpt, file.Matches = blocks.placeholder(file.Content), blocks.placeholder(file.Excerpt), blocks.placeholder(file.Matches)
		files[i] = file
	}
	result.Files = files
	return blocks.render(result)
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
	writeBlockLines(out, indent+"  ", text)
}

// writeBlockLines writes the lines of a literal block scalar with their
// indentation, which blank lines do not have.
func writeBlockLines(out *strings.Builder, indent, text string) {
	for line := range strings.Lines(text) {
		line = strings.TrimSuffix(line, "\n")
		if line == "" {
			out.WriteString("\n")
			continue
		}
		out.WriteString(indent + line + "\n")
	}
}

// artifactReadOptions holds normalized path patterns, validated limits and a compiled search expression.
type artifactReadOptions struct {
	patterns                      []string
	grep                          *regexp.Regexp
	context, start, end, maxBytes int
	ranged, count                 bool
}

// options normalizes the path patterns and validates selectors, line ranges and byte limits.
// A path can be the exact name of a file whatever its characters, so selectFiles
// validates the patterns once the files are known.
func (input readFluxArtifactFilesInput) options() (artifactReadOptions, error) {
	o := artifactReadOptions{ranged: input.StartLine != nil || input.EndLine != nil, count: input.Count}
	if o.ranged && len(input.Paths) != 1 {
		return o, errArtifactRange
	}
	if input.Context != nil && input.Grep == "" {
		return o, errors.New("context needs grep")
	}
	if o.count && input.Grep == "" {
		return o, errors.New("count needs grep")
	}
	if o.count && input.Context != nil {
		return o, errors.New("context is not allowed with count")
	}
	if len(input.Paths) == 0 && input.Grep == "" {
		return o, errors.New("paths are required unless grep is set")
	}
	if len(input.Paths) > artifactPathsLimit {
		return o, fmt.Errorf("at most %d paths are allowed", artifactPathsLimit)
	}
	for _, p := range input.Paths {
		o.patterns = append(o.patterns, artifactPath(p))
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
	if o.count {
		return o, nil
	}
	o.maxBytes, err = artifactInteger("max_bytes", input.MaxBytes, artifactContentLimit, 1, artifactContentLimit)
	return o, err
}

// keepText reports whether selectFiles can select the file, so that a read
// retains only that text: the file has the exact name of a path or matches it as
// a glob. A grep without paths selects every file.
func (o artifactReadOptions) keepText(name string) bool {
	for _, p := range o.patterns {
		if p == name || doublestar.MatchUnvalidated(p, name) {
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
	names, unmatched, err := a.selectFiles(input.Paths, opts.ranged)
	if err != nil {
		return NewToolResultError(err.Error())
	}
	result := artifactReadResult{ArtifactContext: a.ArtifactContext, Unmatched: unmatched}
	searched, matched, matchLines, remaining := 0, 0, 0, artifactContentLimit
	overhead := artifactFileOverhead
	if opts.count {
		overhead = artifactCountOverhead
	}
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
		cost := len(name) + overhead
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
		n, cut, err := file.readText(ctx, f.text, opts, budget)
		if err != nil {
			return NewToolResultError(fmt.Sprintf("%s: %s: %v", a.Source.Object, name, err))
		}
		if opts.grep != nil && file.MatchLines == 0 {
			continue
		}
		matched++
		matchLines += file.MatchLines
		cost += file.cutOverhead()
		if (cut || cost+n > remaining) && len(result.Files) > 0 {
			omit(name)
			continue
		}
		remaining = max(remaining-cost-n, 0)
		result.Files = append(result.Files, file)
	}
	if opts.grep != nil {
		result.FilesSearched, result.FilesMatched, result.MatchLines = &searched, &matched, &matchLines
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
// A path that is the exact name of a file selects that file only. Any other path is a
// pattern, which is rejected when it is invalid, or a glob in a ranged read.
// The files selected are among the ones that keepText retains during unpacking.
func (a *artifactArchive) selectFiles(paths []string, ranged bool) ([]string, []unmatchedPath, error) {
	names := slices.Sorted(maps.Keys(a.files))
	if len(paths) == 0 {
		return names, nil, nil
	}
	selected := map[string]bool{}
	var unmatched []unmatchedPath
	var dirs []string
	for _, raw := range paths {
		p := artifactPath(raw)
		if _, ok := a.files[p]; ok {
			selected[p] = true
			continue
		}
		if ranged && strings.ContainsAny(p, globChars) {
			return nil, nil, errArtifactRange
		}
		if !doublestar.ValidatePattern(p) {
			return nil, nil, fmt.Errorf("%w %s", errArtifactPattern, raw)
		}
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
			if strings.ContainsAny(path.Base(p), globChars) && dir != "." {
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

// matchScanner finds the lines that match an expression, from the line after
// line up to end, without buffering them. It counts the matches, and keeps the
// upcoming and the previous one for the line that the reader is at.
type matchScanner struct {
	grep               *regexp.Regexp
	text               string
	line, end          int
	count              int
	upcoming, previous int
}

// next returns the number of the following matching line, or 0 when none is left.
func (s *matchScanner) next(ctx context.Context) (int, error) {
	for s.line < s.end {
		var candidate string
		candidate, s.text, _ = strings.Cut(s.text, "\n")
		s.line++
		if s.line%artifactScanLines == 0 && ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if s.grep.MatchString(candidate) {
			s.count++
			return s.line, nil
		}
	}
	return 0, nil
}

// advance moves the reader to a line, and reports whether the line is a match
// or within around lines of one.
func (s *matchScanner) advance(ctx context.Context, num, around int) (bool, error) {
	if s.upcoming < num {
		match, err := s.next(ctx)
		if err != nil {
			return false, err
		}
		s.upcoming = match
	}
	if s.upcoming == num {
		s.previous = num
	}
	before := s.upcoming >= num && s.upcoming-num <= around
	after := s.previous > 0 && num-s.previous <= around
	return before || after, nil
}

// drain scans the remaining lines, adding their matches to the count.
func (s *matchScanner) drain(ctx context.Context) error {
	for {
		if match, err := s.next(ctx); match == 0 || err != nil {
			return err
		}
	}
}

// countLines returns the number of lines, with or without a line feed at the end of the text.
func countLines(text string) int {
	lines := strings.Count(text, "\n")
	if text != "" && !strings.HasSuffix(text, "\n") {
		lines++
	}
	return lines
}

// skipLines returns the text from the given 1-based line on.
func skipLines(ctx context.Context, text string, start int) (string, error) {
	for num := 1; num < start; num++ {
		if num%artifactScanLines == 0 && ctx.Err() != nil {
			return "", ctx.Err()
		}
		_, text, _ = strings.Cut(text, "\n")
	}
	return text, nil
}

// linePrefix returns the synthetic prefix of a line, or of a line around a match.
func linePrefix(num int, around bool) string {
	if around {
		return strconv.Itoa(num) + "-\t"
	}
	return strconv.Itoa(num) + ":\t"
}

// cutLine returns the head of a prefixed line within limit bytes, without splitting a character.
func cutLine(prefix, line string, limit int) string {
	head := prefix + line[:min(len(line), limit)]
	head = head[:min(len(head), limit)]
	for !utf8.ValidString(head) {
		head = head[:len(head)-1]
	}
	return head
}

// readText formats the requested lines within max_bytes of content and within
// budget bytes of rendered YAML, retaining whole lines when possible. A search
// counts the matching lines up to the end of the range, also after the text is
// cut, and returns no text when only the count is requested. It returns the
// rendered size and whether the budget, not max_bytes, cut the text.
func (f *artifactReadFile) readText(ctx context.Context, text string, o artifactReadOptions, budget int) (int, bool, error) {
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	lines := countLines(text)
	f.Lines = &lines
	if o.ranged && o.start > lines {
		return 0, false, errors.New("start_line is past the end of the file")
	}
	end := min(o.end, lines)
	text, err := skipLines(ctx, text, o.start)
	if err != nil {
		return 0, false, err
	}
	// A second cursor locates upcoming matches without buffering an entire file's lines.
	search := matchScanner{grep: o.grep, text: text, line: o.start - 1, end: end}
	if o.count {
		if err := search.drain(ctx); err != nil {
			return 0, false, err
		}
		f.MatchLines = search.count
		return 0, false, nil
	}
	var buf strings.Builder
	last, rendered, returned, cut := 0, 0, 0, false
	for num := o.start; num <= end; num++ {
		if num%artifactScanLines == 0 && ctx.Err() != nil {
			return 0, false, ctx.Err()
		}
		line, tail, newline := strings.Cut(text, "\n")
		text = tail
		prefix := ""
		if o.grep != nil {
			show, err := search.advance(ctx, num, o.context)
			if err != nil {
				return 0, false, err
			}
			if !show && search.upcoming < num {
				break
			}
			if !show {
				continue
			}
			if last > 0 && last+1 != num {
				prefix = "--\n"
			}
		}
		if o.ranged || o.grep != nil {
			prefix += linePrefix(num, o.grep != nil && num != search.upcoming)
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
				head := cutLine(prefix, line, limit)
				// Only the line feed may have been left out.
				if num == search.upcoming && len(head) == len(prefix)+len(line) {
					returned++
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
		if num == search.upcoming {
			returned++
		}
		rendered += cost
		last = num
	}
	more := last < end
	if o.grep != nil {
		// The matches after the text stopped fitting are counted too.
		located := search.count
		if err := search.drain(ctx); err != nil {
			return 0, false, err
		}
		more = search.upcoming > last || search.count > located
		f.MatchLines = search.count
		if f.Truncated {
			f.MatchLinesReturned = &returned
		}
	}
	if f.Truncated && more {
		f.NextStartLine = last + 1
	}
	f.setText(buf.String(), o, last, end)
	return max(rendered, buf.Len()), cut, nil
}

// setText reports the text under the key of its form, with the range it covers:
// up to the last line returned for a read, and up to the last line searched for a search.
func (f *artifactReadFile) setText(text string, o artifactReadOptions, last, end int) {
	value := blockText(text)
	if o.ranged {
		f.StartLine, f.EndLine = o.start, end
	}
	switch {
	case o.grep != nil:
		if last > 0 {
			f.Matches = &value
		}
	case o.ranged:
		f.Excerpt = &value
		f.EndLine = last
	default:
		f.Content = &value
	}
}
