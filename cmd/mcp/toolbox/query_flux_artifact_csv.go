// Copyright 2027 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package toolbox

import (
	"cmp"
	"container/heap"
	"context"
	"encoding/binary"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"iter"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/controlplaneio-fluxcd/flux-operator/cmd/mcp/k8s"
)

// ToolQueryFluxArtifactCSV is the name of the query_flux_artifact_csv tool.
const ToolQueryFluxArtifactCSV = "query_flux_artifact_csv"

func init() {
	systemTools[ToolQueryFluxArtifactCSV] = systemTool{readOnly: true, inCluster: true, clusterOnly: true}
}

// queryFluxArtifactCSVInput defines the parameters for query_flux_artifact_csv.
type queryFluxArtifactCSVInput struct {
	Kind       string         `json:"kind"                 jsonschema:"Kind of the Flux resource: GitRepository, OCIRepository, Bucket, HelmChart, ExternalArtifact, Kustomization or HelmRelease."`
	Name       string         `json:"name"                 jsonschema:"Name of the resource."`
	Namespace  string         `json:"namespace"            jsonschema:"Namespace of the resource."`
	Paths      []string       `json:"paths"                jsonschema:"CSV file paths or doublestar globs relative to the artifact root, up to 100. All selected files must have the same header line."`
	Where      []csvCondition `json:"where,omitempty"      jsonschema:"Conditions that a row must meet, all of them, up to 20."`
	Columns    []string       `json:"columns,omitempty"    jsonschema:"Columns to return, in this order. Defaults to all the columns of the header; add _file for the file of each row. Not with group_by or aggregates."`
	GroupBy    []string       `json:"group_by,omitempty"   jsonschema:"Columns that define a group, up to 10; _file groups by file. Returns one row per group, with a count column."`
	Aggregates []csvAggregate `json:"aggregates,omitempty" jsonschema:"More columns per group, up to 10, each named <op>_<column>. Without group_by, all the rows that meet where are one group."`
	OrderBy    []csvOrder     `json:"order_by,omitempty"   jsonschema:"Columns of the answer to sort by, up to 5; for groups these include count and the aggregates. Defaults to file and line order, or to the group_by values."`
	Limit      *float64       `json:"limit,omitempty"      jsonschema:"Max rows to return (1-500). Defaults to 50."`
	Offset     *float64       `json:"offset,omitempty"     jsonschema:"Rows to skip (0-10000). Defaults to 0."`
}

// csvCondition compares the cell of a column with one value or with a list of values.
type csvCondition struct {
	Column string   `json:"column"           jsonschema:"Column of the header line, or _file for the file of the row."`
	Op     string   `json:"op"               jsonschema:"One of =, !=, <, <=, >, >=, matches, not matches. = and != compare as text. <, <=, >, >= compare as numbers when value is a number, and then match only numeric cells; otherwise as text. They never match an empty cell. matches and not matches take a case-insensitive RE2 expression."`
	Value  *string  `json:"value,omitempty"  jsonschema:"Value to compare with; can be empty. Set value or values, not both."`
	Values []string `json:"values,omitempty" jsonschema:"Values for = (any of them) or != (none of them), up to 1000."`
}

// csvAggregate computes one more column for each group.
type csvAggregate struct {
	Op     string `json:"op"     jsonschema:"One of count_distinct, sum, min, max. sum adds the cells that are numbers; min and max skip empty cells; count_distinct counts empty as a value."`
	Column string `json:"column" jsonschema:"Column to aggregate."`
}

// csvOrder sorts the answer by one of its columns.
type csvOrder struct {
	Column string `json:"column"         jsonschema:"Column of the answer to sort by."`
	Desc   bool   `json:"desc,omitempty" jsonschema:"Sort from high to low. Defaults to false. Empty cells sort last either way."`
}

const (
	// csvFileColumn is the column added to every row: the path of its file in the artifact.
	csvFileColumn = "_file"
	// csvCountColumn is the column added to every group: its number of rows.
	csvCountColumn = "count"

	// csvWhereLimit bounds the conditions of one query.
	csvWhereLimit = 20
	// csvValuesLimit bounds the values of one condition.
	csvValuesLimit = 1000
	// csvGroupByLimit bounds the columns that define a group.
	csvGroupByLimit = 10
	// csvAggregatesLimit bounds the aggregates of one query.
	csvAggregatesLimit = 10
	// csvOrderByLimit bounds the columns an answer is sorted by.
	csvOrderByLimit = 5
	// csvOffsetLimit is the highest number of rows that a query can skip.
	csvOffsetLimit = 10000
	// csvCellsLimit bounds the cells of one record, whose memory is many times their text.
	csvCellsLimit = 100000
	// csvGroupsLimit bounds the groups held in memory by one query.
	csvGroupsLimit = 100000
	// csvDistinctLimit bounds the values held in memory for count_distinct over all the groups of one query.
	csvDistinctLimit = 1000000
	// csvKeptBytesLimit bounds the size of the records held in memory to sort the answer of one query.
	csvKeptBytesLimit = 64 << 20
	// csvCellOverhead is the size that a cell held in memory adds to its text:
	// the string header and the allocation.
	csvCellOverhead = 32
	// csvColumnListLimit bounds the bytes of the column names listed in an error.
	csvColumnListLimit = 4096
)

// The operators of a condition.
const (
	csvOpEqual          = "="
	csvOpNotEqual       = "!="
	csvOpLess           = "<"
	csvOpLessOrEqual    = "<="
	csvOpGreater        = ">"
	csvOpGreaterOrEqual = ">="
	csvOpMatches        = "matches"
	csvOpNotMatches     = "not matches"
)

// The operators of an aggregate.
const (
	csvOpCountDistinct = "count_distinct"
	csvOpSum           = "sum"
	csvOpMin           = "min"
	csvOpMax           = "max"
)

var (
	// csvConditionOps lists the operators of a condition, in the order of the schema.
	csvConditionOps = []string{
		csvOpEqual, csvOpNotEqual, csvOpLess, csvOpLessOrEqual, csvOpGreater, csvOpGreaterOrEqual, csvOpMatches, csvOpNotMatches,
	}
	// csvAggregateOps lists the operators of an aggregate, in the order of the schema.
	csvAggregateOps = []string{csvOpCountDistinct, csvOpSum, csvOpMin, csvOpMax}
)

// queryFluxArtifactCSVSchema infers the input schema and adds the enums of the
// two op fields, which a struct tag cannot hold.
func queryFluxArtifactCSVSchema() *jsonschema.Schema {
	schema, err := jsonschema.ForType(reflect.TypeFor[queryFluxArtifactCSVInput](), &jsonschema.ForOptions{})
	if err != nil {
		panic(fmt.Sprintf("AddTool: tool %q: input schema: %v", ToolQueryFluxArtifactCSV, err))
	}
	for property, ops := range map[string][]string{"where": csvConditionOps, "aggregates": csvAggregateOps} {
		op := schema.Properties[property].Items.Properties["op"]
		for _, value := range ops {
			op.Enum = append(op.Enum, value)
		}
	}
	return schema
}

// csvQueryResult describes the rows read and holds the page of the answer.
// RowsTotal counts the rows of the answer before the limit and the offset.
type csvQueryResult struct {
	k8s.ArtifactContext `yaml:",inline"`
	FilesQueried        int             `yaml:"filesQueried"`
	RowsScanned         int             `yaml:"rowsScanned"`
	RowsMatched         int             `yaml:"rowsMatched"`
	RowsTotal           int             `yaml:"rowsTotal"`
	Truncated           bool            `yaml:"truncated,omitempty"`
	NextOffset          int             `yaml:"nextOffset,omitempty"`
	Rows                *blockText      `yaml:"rows,omitempty"`
	Unmatched           []unmatchedPath `yaml:"unmatched,omitempty"`
}

// HandleQueryFluxArtifactCSV filters, groups and sorts the rows of the selected CSV files.
func (m *Manager) HandleQueryFluxArtifactCSV(ctx context.Context, _ *mcp.CallToolRequest, input queryFluxArtifactCSVInput) (*mcp.CallToolResult, any, error) {
	if err := CheckScopes(ctx, ToolQueryFluxArtifactCSV, m.readOnly); err != nil {
		return NewToolResultError(err.Error())
	}
	kind, err := artifactKind(input.Kind, input.Namespace, input.Name)
	if err != nil {
		return NewToolResultError(err.Error())
	}
	q, err := input.query()
	if err != nil {
		return NewToolResultError(fmt.Sprintf("%s/%s/%s: %v", kind, input.Namespace, input.Name, err))
	}
	ctx, cancel := context.WithTimeout(ctx, m.timeout)
	defer cancel()
	release, err := m.acquireArtifactSlot(ctx)
	if err != nil {
		return NewToolResultError(err.Error())
	}
	defer release()
	a, err := m.loadArtifact(ctx, kind, input.Namespace, input.Name, q.paths.keepText)
	if err != nil {
		return NewToolResultError(err.Error())
	}
	names, unmatched, err := a.selectFiles(input.Paths, false)
	if errors.Is(err, errArtifactPattern) {
		err = fmt.Errorf("%s: %w", a.Source.Object, err)
	}
	if err != nil {
		return NewToolResultError(err.Error())
	}
	result := csvQueryResult{ArtifactContext: a.ArtifactContext, FilesQueried: len(names), Unmatched: unmatched}
	if len(names) > 0 {
		if err := q.run(ctx, a.files, names, &result); err != nil {
			return NewToolResultError(fmt.Sprintf("%s: %v", a.Source.Object, err))
		}
	}
	blocks, err := newArtifactBlocks()
	if err != nil {
		return NewToolResultErrorFromErr("Failed marshalling data", err)
	}
	result.Rows = blocks.placeholder(result.Rows)
	data, err := blocks.render(result)
	if err != nil {
		return NewToolResultErrorFromErr("Failed marshalling data", err)
	}
	return NewToolResultText(data)
}

// csvQuery holds the validated input and, once bind has run, the position of
// every column it names. A row is read as the cells of its record followed by
// the path of its file, so positions count in columns.
type csvQuery struct {
	input         queryFluxArtifactCSVInput
	paths         artifactReadOptions
	conditions    []func(cell string) bool
	limit, offset int

	files map[string]archiveFile
	names []string
	// columns are the columns of the header and csvFileColumn after them.
	columns []string
	// where and aggregates are the positions of the columns of each condition and aggregate.
	where, aggregates []int
	// selected are the positions of the columns to return, or of the columns of a group.
	selected []int
	// answer names the columns of the answer.
	answer []string
	sorts  []csvSort
}

// csvSort sorts by the column of the answer at index.
type csvSort struct {
	index         int
	desc, numeric bool
}

// query validates the parameters that do not depend on the files and compiles the conditions.
func (input queryFluxArtifactCSVInput) query() (*csvQuery, error) {
	if len(input.Paths) == 0 {
		return nil, errors.New("paths are required")
	}
	for _, list := range []struct {
		length, limit int
		name          string
	}{
		{len(input.Paths), artifactPathsLimit, "paths"},
		{len(input.Where), csvWhereLimit, "where conditions"},
		{len(input.GroupBy), csvGroupByLimit, "group_by columns"},
		{len(input.Aggregates), csvAggregatesLimit, "aggregates"},
		{len(input.OrderBy), csvOrderByLimit, "order_by columns"},
	} {
		if list.length > list.limit {
			return nil, fmt.Errorf("at most %d %s are allowed", list.limit, list.name)
		}
	}
	q := &csvQuery{input: input}
	for _, p := range input.Paths {
		q.paths.patterns = append(q.paths.patterns, artifactPath(p))
	}
	var err error
	if q.limit, err = artifactInteger("limit", input.Limit, 50, 1, 500); err != nil {
		return nil, err
	}
	if q.offset, err = artifactInteger("offset", input.Offset, 0, 0, csvOffsetLimit); err != nil {
		return nil, err
	}
	if len(input.Columns) > 0 && q.grouped() {
		return nil, errors.New("columns cannot be combined with group_by or aggregates")
	}
	for i, condition := range input.Where {
		match, err := condition.compile()
		if err != nil {
			return nil, fmt.Errorf("where[%d]: %w", i, err)
		}
		q.conditions = append(q.conditions, match)
	}
	for i, aggregate := range input.Aggregates {
		if aggregate.Column == "" {
			return nil, fmt.Errorf("aggregates[%d]: column is required", i)
		}
		if !slices.Contains(csvAggregateOps, aggregate.Op) {
			return nil, fmt.Errorf("aggregates[%d]: unknown op %s", i, aggregate.Op)
		}
	}
	for i, order := range input.OrderBy {
		if order.Column == "" {
			return nil, fmt.Errorf("order_by[%d]: column is required", i)
		}
		if slices.ContainsFunc(input.OrderBy[:i], func(o csvOrder) bool { return o.Column == order.Column }) {
			return nil, fmt.Errorf("order_by[%d]: column %s is listed twice", i, order.Column)
		}
	}
	return q, nil
}

// grouped reports whether the rows of the answer are groups.
func (q *csvQuery) grouped() bool {
	return len(q.input.GroupBy) > 0 || len(q.input.Aggregates) > 0
}

// compile validates the condition and returns the test of a cell.
func (c csvCondition) compile() (func(cell string) bool, error) {
	equality := c.Op == csvOpEqual || c.Op == csvOpNotEqual
	switch {
	case c.Column == "":
		return nil, errors.New("column is required")
	case !slices.Contains(csvConditionOps, c.Op):
		return nil, fmt.Errorf("unknown op %s", c.Op)
	case c.Value != nil && c.Values != nil:
		return nil, errors.New("set value or values, not both")
	case c.Value == nil && len(c.Values) == 0:
		return nil, errors.New("value or values is required")
	case c.Values != nil && !equality:
		return nil, errors.New("values needs the op = or !=")
	case len(c.Values) > csvValuesLimit:
		return nil, fmt.Errorf("at most %d values are allowed", csvValuesLimit)
	}
	switch c.Op {
	case csvOpEqual, csvOpNotEqual:
		values := c.Values
		if c.Value != nil {
			values = []string{*c.Value}
		}
		set := make(map[string]struct{}, len(values))
		for _, value := range values {
			set[value] = struct{}{}
		}
		return func(cell string) bool {
			_, found := set[cell]
			return found == (c.Op == csvOpEqual)
		}, nil
	case csvOpMatches, csvOpNotMatches:
		expression, err := regexp.Compile("(?i)" + *c.Value)
		if err != nil {
			return nil, fmt.Errorf("invalid expression: %w", err)
		}
		return func(cell string) bool {
			return expression.MatchString(cell) == (c.Op == csvOpMatches)
		}, nil
	}
	return csvComparison(c.Op, *c.Value), nil
}

// csvComparison returns the test of an order operator: between numbers when the
// value is one, and between texts otherwise. Empty cells never pass it.
func csvComparison(op, value string) func(cell string) bool {
	holds := func(order int) bool {
		switch op {
		case csvOpLess:
			return order < 0
		case csvOpLessOrEqual:
			return order <= 0
		case csvOpGreater:
			return order > 0
		default:
			return order >= 0
		}
	}
	if number, ok := csvNumber(value); ok {
		return func(cell string) bool {
			n, ok := csvNumber(cell)
			return ok && holds(cmp.Compare(n, number))
		}
	}
	return func(cell string) bool {
		return cell != "" && holds(strings.Compare(cell, value))
	}
}

// csvNumber parses an optional minus sign, digits, and an optional point with
// digits after it. Any other text, and a number out of the range of a float64,
// is not a number.
func csvNumber(text string) (float64, bool) {
	whole, fraction, point := strings.Cut(strings.TrimPrefix(text, "-"), ".")
	if !csvDigits(whole) || (point && !csvDigits(fraction)) {
		return 0, false
	}
	number, err := strconv.ParseFloat(text, 64)
	return number, err == nil
}

// csvDigits reports whether the text is one or more decimal digits.
func csvDigits(text string) bool {
	for i := range len(text) {
		if text[i] < '0' || text[i] > '9' {
			return false
		}
	}
	return text != ""
}

// run answers the query from the text of the named files, which are in path order.
func (q *csvQuery) run(ctx context.Context, files map[string]archiveFile, names []string, result *csvQueryResult) error {
	q.files, q.names = files, names
	if err := q.checkPaths(); err != nil {
		return err
	}
	header, err := q.readHeaders(ctx)
	if err != nil {
		return err
	}
	if err := q.bind(header); err != nil {
		return err
	}
	numeric, err := q.numericColumns(ctx)
	if err != nil {
		return err
	}
	var rows []csvRow
	if q.grouped() {
		rows, err = q.collectGroups(ctx, numeric, result)
	} else {
		rows, err = q.collectRows(ctx, numeric, result)
	}
	if err != nil {
		return err
	}
	text, returned, err := q.formatRows(rows)
	if err != nil {
		return err
	}
	rendered := blockText(text)
	result.Rows = &rendered
	if next := q.offset + returned; next < result.RowsTotal {
		result.Truncated = true
		if next <= csvOffsetLimit {
			result.NextOffset = next
		}
	}
	return nil
}

// checkPaths fails when the query names csvFileColumn and the path of a file is not text.
func (q *csvQuery) checkPaths() error {
	named := slices.Contains(q.input.Columns, csvFileColumn) || slices.Contains(q.input.GroupBy, csvFileColumn) ||
		slices.ContainsFunc(q.input.Where, func(c csvCondition) bool { return c.Column == csvFileColumn }) ||
		slices.ContainsFunc(q.input.Aggregates, func(a csvAggregate) bool { return a.Column == csvFileColumn })
	if !named {
		return nil
	}
	for _, name := range q.names {
		// A path is returned as it is, so one that the normalization changes is not text.
		if text, notText := artifactText([]byte(name)); notText || text != name {
			return fmt.Errorf("%q: path is not text, %s cannot be used", name, csvFileColumn)
		}
	}
	return nil
}

// readHeaders returns the header that all the files share.
func (q *csvQuery) readHeaders(ctx context.Context) ([]string, error) {
	var header []string
	for _, name := range q.names {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		fileHeader, err := readCSVHeader(q.files[name])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if header == nil {
			header = fileHeader
		}
		if !slices.Equal(header, fileHeader) {
			return nil, fmt.Errorf("%s and %s: different headers", q.names[0], name)
		}
	}
	return header, nil
}

// checkCSVCells fails on the first record of more than csvCellsLimit cells,
// without reading the cells. A line continues the record while the quotes of the
// record are odd. The commas of a record bound its cells, and the ones in quoted
// cells are told apart only when they pass the limit.
func checkCSVCells(text string) error {
	start, end, first, line := 0, 0, 1, 0
	commas, quotes := 0, 0
	for next := range strings.Lines(text) {
		line++
		end += len(next)
		commas += strings.Count(next, ",")
		quotes += strings.Count(next, `"`)
		if quotes%2 == 1 && end < len(text) {
			continue
		}
		if commas >= csvCellsLimit && countCSVCells(text[start:end]) > csvCellsLimit {
			return fmt.Errorf("record on line %d has more than %d cells", first, csvCellsLimit)
		}
		start, first, commas, quotes = end, line+1, 0, 0
	}
	return nil
}

// countCSVCells returns the number of cells of a record: one more than its commas outside quotes.
func countCSVCells(record string) int {
	cells, quoted := 1, false
	for i := range len(record) {
		switch {
		case record[i] == '"':
			quoted = !quoted
		case record[i] == ',' && !quoted:
			cells++
		}
	}
	return cells
}

// readCSVHeader returns the column names of a file, which must be unique and not
// empty. It fails when any record of the file has too many cells to be read.
func readCSVHeader(file archiveFile) ([]string, error) {
	if file.symlink {
		return nil, errors.New("symlink")
	}
	if file.binary {
		return nil, errors.New("binary file")
	}
	if err := checkCSVCells(file.text); err != nil {
		return nil, err
	}
	header, err := csv.NewReader(strings.NewReader(file.text)).Read()
	if err == io.EOF {
		return nil, errors.New("empty file")
	}
	if err != nil {
		return nil, fmt.Errorf("invalid CSV: %w", err)
	}
	seen := make(map[string]bool, len(header))
	for _, column := range header {
		switch {
		case column == "":
			return nil, errors.New("header has an empty column name")
		case column == csvFileColumn:
			return nil, fmt.Errorf("header has a column named %s", csvFileColumn)
		case seen[column]:
			return nil, fmt.Errorf("header has column %s twice", column)
		}
		seen[column] = true
	}
	return header, nil
}

// bind finds the position of every column that the query names, and names the columns of the answer.
func (q *csvQuery) bind(header []string) error {
	q.columns = append(slices.Clone(header), csvFileColumn)
	positions := make(map[string]int, len(q.columns))
	for i, column := range q.columns {
		positions[column] = i
	}
	find := func(field, column string) (int, error) {
		i, ok := positions[column]
		if !ok {
			return 0, fmt.Errorf("%s: unknown column %s; columns: %s", field, column, csvColumnList(q.columns))
		}
		return i, nil
	}
	for i, condition := range q.input.Where {
		position, err := find(fmt.Sprintf("where[%d]", i), condition.Column)
		if err != nil {
			return err
		}
		q.where = append(q.where, position)
	}
	field, selected := "columns", q.input.Columns
	if q.grouped() {
		field, selected = "group_by", q.input.GroupBy
	} else if len(selected) == 0 {
		selected = header
	}
	for _, column := range selected {
		position, err := find(field, column)
		if err != nil {
			return err
		}
		q.selected = append(q.selected, position)
	}
	q.answer = slices.Clone(selected)
	if q.grouped() {
		q.answer = append(q.answer, csvCountColumn)
	}
	for i, aggregate := range q.input.Aggregates {
		position, err := find(fmt.Sprintf("aggregates[%d]", i), aggregate.Column)
		if err != nil {
			return err
		}
		q.aggregates = append(q.aggregates, position)
		q.answer = append(q.answer, aggregate.Op+"_"+aggregate.Column)
	}
	return q.bindOrder()
}

// isFile reports whether the position is the one of csvFileColumn.
func (q *csvQuery) isFile(column int) bool { return column == len(q.columns)-1 }

// bindOrder finds the columns of the answer to sort by, whose names must be unique.
func (q *csvQuery) bindOrder() error {
	positions := make(map[string]int, len(q.answer))
	for i, column := range q.answer {
		if _, ok := positions[column]; ok {
			return fmt.Errorf("column %s is in the answer twice", column)
		}
		positions[column] = i
	}
	for i, order := range q.input.OrderBy {
		index, ok := positions[order.Column]
		if !ok {
			return fmt.Errorf("order_by[%d]: unknown column %s; columns of the answer: %s", i, order.Column, csvColumnList(q.answer))
		}
		q.sorts = append(q.sorts, csvSort{index: index, desc: order.Desc})
	}
	return nil
}

// csvColumnList lists the first column and the next ones that fit
// csvColumnListLimit, and counts the rest.
func csvColumnList(columns []string) string {
	var list strings.Builder
	for i, column := range columns {
		if i > 0 {
			if list.Len()+len(", ")+len(column) > csvColumnListLimit {
				fmt.Fprintf(&list, " and %d more", len(columns)-i)
				break
			}
			list.WriteString(", ")
		}
		list.WriteString(column)
	}
	return list.String()
}

// csvRecord is a row read from a file. Its cells are valid until the next record
// is read, except for the last one, which is the path of the file. FileIndex is
// the position of the file among the files of the query.
type csvRecord struct {
	cells     []string
	file      string
	fileIndex int
	line      int
}

// records reads the rows of the files one at a time, in path order and then in
// line order, up to the first error.
func (q *csvQuery) records(ctx context.Context) iter.Seq2[csvRecord, error] {
	return func(yield func(csvRecord, error) bool) {
		read := 0
		var cells []string
		for i, name := range q.names {
			if err := ctx.Err(); err != nil {
				yield(csvRecord{}, err)
				return
			}
			reader := csv.NewReader(strings.NewReader(q.files[name].text))
			reader.ReuseRecord = true
			for header := true; ; header = false {
				record, err := reader.Read()
				if err == io.EOF {
					break
				}
				if err != nil {
					yield(csvRecord{}, fmt.Errorf("%s: invalid CSV: %w", name, err))
					return
				}
				if header {
					continue
				}
				read++
				if read%artifactScanLines == 0 && ctx.Err() != nil {
					yield(csvRecord{}, ctx.Err())
					return
				}
				cells = append(append(cells[:0], record...), name)
				line, _ := reader.FieldPos(0)
				if !yield(csvRecord{cells: cells, file: name, fileIndex: i, line: line}, nil) {
					return
				}
			}
		}
	}
}

// matches reports whether the row meets every condition.
func (q *csvQuery) matches(record csvRecord) bool {
	for i, condition := range q.conditions {
		if !condition(record.cells[q.where[i]]) {
			return false
		}
	}
	return true
}

// numericColumns reports which of the columns to sort by, or to take the min or
// the max of, compare as numbers: the ones with no other text than numbers and
// empty cells in the rows that meet the conditions. The answer depends on the
// last row as much as on the first, so the rows are read once for it alone.
func (q *csvQuery) numericColumns(ctx context.Context) (map[int]bool, error) {
	numeric := map[int]bool{}
	if !q.grouped() {
		for _, s := range q.sorts {
			numeric[q.selected[s.index]] = true
		}
	}
	for i, aggregate := range q.input.Aggregates {
		if aggregate.Op == csvOpMin || aggregate.Op == csvOpMax {
			numeric[q.aggregates[i]] = true
		}
	}
	if len(numeric) == 0 {
		return numeric, nil
	}
	for record, err := range q.records(ctx) {
		if err != nil {
			return nil, err
		}
		if !q.matches(record) {
			continue
		}
		for column := range numeric {
			if cell := record.cells[column]; cell != "" {
				if _, ok := csvNumber(cell); !ok {
					delete(numeric, column)
				}
			}
		}
		if len(numeric) == 0 {
			break
		}
	}
	return numeric, nil
}

// collectRows returns the page of an answer made of the rows that meet the conditions.
func (q *csvQuery) collectRows(ctx context.Context, numeric map[int]bool, result *csvQueryResult) ([]csvRow, error) {
	for i, s := range q.sorts {
		q.sorts[i].numeric = numeric[q.selected[s.index]]
	}
	page := q.newPage()
	row := csvRow{cells: make([]string, len(q.selected))}
	for record, err := range q.records(ctx) {
		if err != nil {
			return nil, err
		}
		result.RowsScanned++
		if !q.matches(record) {
			continue
		}
		result.RowsMatched++
		for i, column := range q.selected {
			row.cells[i] = record.cells[column]
		}
		row.file, row.line, row.number = record.file, record.line, result.RowsMatched
		if err := page.offer(&row); err != nil {
			return nil, err
		}
	}
	result.RowsTotal = result.RowsMatched
	return page.finish(), ctx.Err()
}

// collectGroups returns the page of an answer made of groups of the rows that meet the conditions.
func (q *csvQuery) collectGroups(ctx context.Context, numeric map[int]bool, result *csvQueryResult) ([]csvRow, error) {
	groups := csvGroups{query: q, numeric: numeric, index: map[string]*csvGroup{}}
	if len(q.input.GroupBy) == 0 {
		// All the rows are one group, which exists also when no row meets the conditions.
		if _, err := groups.find(csvRecord{}); err != nil {
			return nil, err
		}
	}
	for record, err := range q.records(ctx) {
		if err != nil {
			return nil, err
		}
		result.RowsScanned++
		if !q.matches(record) {
			continue
		}
		result.RowsMatched++
		if err := groups.add(record); err != nil {
			return nil, err
		}
	}
	result.RowsTotal = len(groups.list)
	rows := make([]csvRow, 0, len(groups.list))
	for i := range q.sorts {
		q.sorts[i].numeric = true
	}
	for i, group := range groups.list {
		if i%artifactScanLines == 0 && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		cells, err := group.cells(q.input.Aggregates)
		if err != nil {
			return nil, err
		}
		rows = append(rows, csvRow{cells: cells})
		for j, s := range q.sorts {
			if cell := cells[s.index]; cell != "" && s.numeric {
				_, q.sorts[j].numeric = csvNumber(cell)
			}
		}
	}
	page := q.newPage()
	for i := range rows {
		if i%artifactScanLines == 0 && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err := page.offer(&rows[i]); err != nil {
			return nil, err
		}
	}
	return page.finish(), ctx.Err()
}

// csvGroups gathers rows into groups, keyed by the text of their group_by cells
// and by the index of the file for csvFileColumn.
type csvGroups struct {
	query    *csvQuery
	numeric  map[int]bool
	index    map[string]*csvGroup
	list     []*csvGroup
	key      []byte
	distinct int
}

// csvGroup holds the group_by cells, the number of rows and the aggregates of a group.
type csvGroup struct {
	values     []string
	count      int
	aggregates []csvAccumulator
}

// csvAccumulator holds the state of one aggregate of a group. Found is set once
// a cell counts for a sum, a min or a max. Decimals is the largest number of
// digits after the point among the cells added to a sum.
type csvAccumulator struct {
	distinct map[string]struct{}
	number   float64
	text     string
	decimals int
	found    bool
}

// find returns the group of a row, and creates it for the first row of the group.
func (g *csvGroups) find(record csvRecord) (*csvGroup, error) {
	// Each cell follows its length, so that different cells never give the same key.
	g.key = g.key[:0]
	for _, column := range g.query.selected {
		if g.query.isFile(column) {
			g.key = binary.AppendUvarint(g.key, uint64(record.fileIndex))
			continue
		}
		g.key = binary.AppendUvarint(g.key, uint64(len(record.cells[column])))
		g.key = append(g.key, record.cells[column]...)
	}
	if group, ok := g.index[string(g.key)]; ok {
		return group, nil
	}
	if len(g.list) == csvGroupsLimit {
		return nil, fmt.Errorf("more than %d groups; add conditions or group by fewer columns", csvGroupsLimit)
	}
	key := string(g.key)
	group := &csvGroup{
		values:     make([]string, 0, len(g.query.selected)),
		aggregates: make([]csvAccumulator, len(g.query.aggregates)),
	}
	// The cells are kept as parts of the key, not as parts of the record. The
	// paths of the files are shared by all the groups.
	start := 0
	for _, column := range g.query.selected {
		value, n := binary.Uvarint(g.key[start:])
		start += n
		if g.query.isFile(column) {
			group.values = append(group.values, g.query.names[value])
			continue
		}
		group.values = append(group.values, key[start:start+int(value)])
		start += int(value)
	}
	g.index[key] = group
	g.list = append(g.list, group)
	return group, nil
}

// add counts a row in its group and in the aggregates of the group.
func (g *csvGroups) add(record csvRecord) error {
	group, err := g.find(record)
	if err != nil {
		return err
	}
	group.count++
	for i, column := range g.query.aggregates {
		accumulator, cell := &group.aggregates[i], record.cells[column]
		switch op := g.query.input.Aggregates[i].Op; op {
		case csvOpCountDistinct:
			if _, ok := accumulator.distinct[cell]; ok {
				continue
			}
			if g.distinct == csvDistinctLimit {
				return fmt.Errorf("more than %d distinct values; add conditions or group by fewer columns", csvDistinctLimit)
			}
			g.distinct++
			if accumulator.distinct == nil {
				accumulator.distinct = map[string]struct{}{}
			}
			if !g.query.isFile(column) {
				cell = strings.Clone(cell)
			}
			accumulator.distinct[cell] = struct{}{}
		case csvOpSum:
			if number, ok := csvNumber(cell); ok {
				_, fraction, _ := strings.Cut(cell, ".")
				accumulator.number += number
				accumulator.decimals = max(accumulator.decimals, len(fraction))
				accumulator.found = true
			}
		default:
			accumulator.keepExtreme(cell, op == csvOpMax, g.numeric[column], g.query.isFile(column))
		}
	}
	return nil
}

// keepExtreme keeps the cell when it is before the kept one, or after it for a
// max. The first of several equal cells stays, and empty cells are skipped. The
// cell is copied unless it is shared, which means that it is not part of a record.
func (a *csvAccumulator) keepExtreme(cell string, highest, numeric, shared bool) {
	if cell == "" {
		return
	}
	var number float64
	if numeric {
		number, _ = csvNumber(cell)
	}
	if a.found {
		order := strings.Compare(cell, a.text)
		if numeric {
			order = cmp.Compare(number, a.number)
		}
		if highest {
			order = -order
		}
		if order >= 0 {
			return
		}
	}
	if !shared {
		cell = strings.Clone(cell)
	}
	a.text, a.number, a.found = cell, number, true
}

// cells returns the row of the group in the answer. A sum has as many digits
// after the point as the most precise cell added to it, and no exponent.
func (g *csvGroup) cells(aggregates []csvAggregate) ([]string, error) {
	cells := make([]string, 0, len(g.values)+1+len(aggregates))
	cells = append(cells, g.values...)
	cells = append(cells, strconv.Itoa(g.count))
	for i, aggregate := range aggregates {
		accumulator, cell := g.aggregates[i], ""
		switch {
		case aggregate.Op == csvOpCountDistinct:
			cell = strconv.Itoa(len(accumulator.distinct))
		case aggregate.Op == csvOpSum && accumulator.found:
			if math.IsInf(accumulator.number, 0) {
				return nil, fmt.Errorf("aggregates[%d]: sum of column %s is out of range", i, aggregate.Column)
			}
			cell = strconv.FormatFloat(accumulator.number, 'f', accumulator.decimals, 64)
			// A sum just below zero can round to zero.
			if strings.Trim(cell, "-0.") == "" {
				cell = strings.TrimPrefix(cell, "-")
			}
		default:
			cell = accumulator.text
		}
		cells = append(cells, cell)
	}
	return cells, nil
}

// csvRow is a row of the answer. File, line and number locate a row that is a
// record: number is its position among the rows that meet the conditions. A row
// that is oversized does not fit an answer, and is kept without its cells.
type csvRow struct {
	cells   []string
	numbers []float64
	file    string
	line    int
	number  int

	oversized bool
}

// csvPage collects the rows of a page. When the rows arrive in the order of the
// answer it keeps the ones of the page only, and none after the first one that
// cannot fit the answer. Otherwise it keeps the first rows of the order up to the
// end of the page, as a heap with the last of them on top. Size is the total size
// of the rows kept: as CSV text when they arrive in order, and in memory for the
// heap, where groups are not counted.
type csvPage struct {
	query   *csvQuery
	ordered bool
	offered int
	rows    []csvRow
	size    int
}

// newPage returns an empty page for the limit and the offset of the query.
func (q *csvQuery) newPage() *csvPage {
	return &csvPage{query: q, ordered: len(q.sorts) == 0 && len(q.input.GroupBy) == 0}
}

// offer adds the row when it belongs to the rows kept. The cells of a record are
// copied, and a group is kept as it is, because it does not change. It fails when
// the records kept to sort would pass csvKeptBytesLimit.
func (p *csvPage) offer(row *csvRow) error {
	end := p.query.offset + p.query.limit
	if p.ordered {
		p.offered++
		// Once the rows kept are larger than an answer, no later row can be returned.
		if p.offered <= p.query.offset || p.offered > end || p.size > artifactContentLimit {
			return nil
		}
		// Each cell is followed by a comma or a line feed.
		size := row.size(1)
		p.size += size
		if size > artifactContentLimit {
			p.rows = append(p.rows, csvRow{file: row.file, line: row.line, number: row.number, oversized: true})
			return nil
		}
		p.rows = append(p.rows, p.keep(row))
		return nil
	}
	row.numbers = row.numbers[:0]
	for _, s := range p.query.sorts {
		var number float64
		if s.numeric {
			number, _ = csvNumber(row.cells[s.index])
		}
		row.numbers = append(row.numbers, number)
	}
	var replaced *csvRow
	if len(p.rows) == end {
		replaced = &p.rows[0]
		if p.query.compare(row, replaced) >= 0 {
			return nil
		}
	}
	if !p.query.grouped() {
		if err := p.reserve(row, replaced); err != nil {
			return err
		}
	}
	if replaced == nil {
		heap.Push(p, p.keep(row))
		return nil
	}
	*replaced = p.keep(row)
	heap.Fix(p, 0)
	return nil
}

// keep returns the row to hold in the page: a copy of a record, or the group itself.
func (p *csvPage) keep(row *csvRow) csvRow {
	if p.query.grouped() {
		return *row
	}
	return row.clone()
}

// reserve counts the size of a record to keep in the heap, less the size of the
// one that it replaces, if any. It fails when the total would pass csvKeptBytesLimit.
func (p *csvPage) reserve(row, replaced *csvRow) error {
	size := p.size + row.size(csvCellOverhead)
	if replaced != nil {
		size -= replaced.size(csvCellOverhead)
	}
	if size > csvKeptBytesLimit {
		return fmt.Errorf("the rows to sort need more than %d MiB; return fewer columns, add conditions or lower the offset", csvKeptBytesLimit>>20)
	}
	p.size = size
	return nil
}

// finish returns the rows of the page in the order of the answer.
func (p *csvPage) finish() []csvRow {
	if p.ordered {
		return p.rows
	}
	slices.SortFunc(p.rows, func(a, b csvRow) int { return p.query.compare(&a, &b) })
	return p.rows[min(p.query.offset, len(p.rows)):]
}

// Len implements heap.Interface.
func (p *csvPage) Len() int { return len(p.rows) }

// Less implements heap.Interface, with the last row of the order first.
func (p *csvPage) Less(i, j int) bool { return p.query.compare(&p.rows[i], &p.rows[j]) > 0 }

// Swap implements heap.Interface.
func (p *csvPage) Swap(i, j int) { p.rows[i], p.rows[j] = p.rows[j], p.rows[i] }

// Push implements heap.Interface.
func (p *csvPage) Push(row any) { p.rows = append(p.rows, row.(csvRow)) }

// Pop implements heap.Interface.
func (p *csvPage) Pop() any {
	last := p.rows[len(p.rows)-1]
	p.rows = p.rows[:len(p.rows)-1]
	return last
}

// size returns the bytes of the cells of the row, with an overhead for each cell.
func (r *csvRow) size(overhead int) int {
	size := len(r.cells) * overhead
	for _, cell := range r.cells {
		size += len(cell)
	}
	return size
}

// clone copies the row with its cells, which are parts of a larger record.
func (r *csvRow) clone() csvRow {
	c := *r
	c.cells = make([]string, len(r.cells))
	for i, cell := range r.cells {
		c.cells[i] = strings.Clone(cell)
	}
	c.numbers = slices.Clone(r.numbers)
	return c
}

// compare orders two rows of the answer by the columns to sort by, with empty
// cells last, then groups by the text of their group_by cells and records by
// their position. Only equal rows compare as 0, which makes the order total.
func (q *csvQuery) compare(a, b *csvRow) int {
	for i, s := range q.sorts {
		x, y := a.cells[s.index], b.cells[s.index]
		if x == "" || y == "" {
			if x == y {
				continue
			}
			if x == "" {
				return 1
			}
			return -1
		}
		order := strings.Compare(x, y)
		if s.numeric {
			order = cmp.Compare(a.numbers[i], b.numbers[i])
		}
		if s.desc {
			order = -order
		}
		if order != 0 {
			return order
		}
	}
	// The group_by cells are the first ones of a group.
	groupBy := len(q.input.GroupBy)
	if order := slices.Compare(a.cells[:groupBy], b.cells[:groupBy]); order != 0 {
		return order
	}
	return cmp.Compare(a.number, b.number)
}

// formatRows writes the header line and the whole rows that fit one answer as
// CSV, and returns the number of rows written. The size counts the rows block
// as it is rendered, with the line of its key and its indentation.
func (q *csvQuery) formatRows(rows []csvRow) (string, int, error) {
	var text strings.Builder
	size := len("rows: |\n")
	appendRecord := func(cells []string) (bool, error) {
		// The rendered record is never smaller than its cells with a separator each.
		if row := (csvRow{cells: cells}); size+row.size(1) > artifactContentLimit {
			return false, nil
		}
		record, err := formatCSVRecord(cells)
		if err != nil {
			return false, err
		}
		var rendered strings.Builder
		writeBlockLines(&rendered, "  ", record)
		size += rendered.Len()
		if size > artifactContentLimit {
			return false, nil
		}
		text.WriteString(record)
		return true, nil
	}
	fits, err := appendRecord(q.answer)
	if err != nil {
		return "", 0, err
	}
	if !fits {
		return "", 0, errors.New("the header line does not fit in one answer; return fewer columns")
	}
	for i, row := range rows {
		if !row.oversized {
			fits, err := appendRecord(row.cells)
			if err != nil {
				return "", 0, err
			}
			if fits {
				continue
			}
		}
		if i > 0 {
			return text.String(), i, nil
		}
		if q.grouped() {
			return "", 0, errors.New("a group does not fit in one answer; group by fewer columns")
		}
		return "", 0, fmt.Errorf("%s: record on line %d does not fit in one answer; return fewer columns", row.file, row.line)
	}
	return text.String(), len(rows), nil
}

// formatCSVRecord returns the cells as a CSV record with its line feed. A single
// empty cell is quoted, because CSV readers skip an empty line.
func formatCSVRecord(cells []string) (string, error) {
	if len(cells) == 1 && cells[0] == "" {
		return "\"\"\n", nil
	}
	var text strings.Builder
	w := csv.NewWriter(&text)
	if err := w.Write(cells); err != nil {
		return "", err
	}
	w.Flush()
	return text.String(), w.Error()
}
