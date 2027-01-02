// Copyright 2027 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package toolbox

import (
	"archive/tar"
	"cmp"
	"context"
	"encoding/csv"
	"fmt"
	"maps"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/gomega"
	yamlv3 "go.yaml.in/yaml/v3"
	authzv1 "k8s.io/api/authorization/v1"
)

const (
	testReportApp = "images/registry.example.com/app/1a2b3c4d5e6f-linux-amd64.csv"
	testReportWeb = "images/registry.example.com/team/web/6f5e4d3c2b1a-linux-arm64.csv"
)

// testReportHeader is the header line of the image files of the test report.
var testReportHeader = []string{"severity", "state", "id", "package", "version", "fix", "score"}

// testReportRows holds the rows of the image files of the test report.
var testReportRows = map[string][][]string{
	testReportApp: {
		{"critical", "fixed", "CVE-2026-10001", "libexample", "1.10", "1.12", "9.8"},
		{"high", "fixed", "CVE-2026-10002", "libexample", "1.10", "1.12", "7.5"},
		{"high", "affected", "CVE-2026-10003", "zlib", "1.3", "", "10"},
		{"low", "fixed", "CVE-2026-10004", "example-tls", "3.0.1", "3.0.9", "2"},
		{"high", "fixed", "CVE-2026-10005", "example-tls", "3.0.1", "3.0.9", ""},
	},
	testReportWeb: {
		{"high", "fixed", "CVE-2026-10002", "libexample", "1.10", "1.12", "7.5"},
		{"critical", "fixed", "CVE-2026-10001", "libexample", "1.1", "1.12, 2.0", "9.8"},
		{"medium", "affected", "CVE-2026-10006", "zlib", "1.3", "", "5.3"},
	},
}

// testCSV renders a header line and rows as CSV.
func testCSV(t *testing.T, header []string, rows ...[]string) string {
	t.Helper()
	var text strings.Builder
	w := csv.NewWriter(&text)
	NewWithT(t).Expect(w.WriteAll(append([][]string{header}, rows...))).To(Succeed())
	return text.String()
}

// newCSVFixture serves an archive of the given files.
func newCSVFixture(t *testing.T, files map[string]string) *artifactFixture {
	t.Helper()
	entries := make([]testArchiveFile, 0, len(files))
	for _, name := range slices.Sorted(maps.Keys(files)) {
		entries = append(entries, testArchiveFile{name, files[name], tar.TypeReg})
	}
	return newArtifactFixtureWith(t, buildTestArchive(t, entries))
}

// newReportFixture serves a small vulnerability report.
func newReportFixture(t *testing.T) *artifactFixture {
	t.Helper()
	files := map[string]string{
		"index.csv": testCSV(t, []string{"image", "file", "workloads"},
			[]string{"registry.example.com/app:v1", testReportApp, "Deployment/app; CronJob/app"},
			[]string{"registry.example.com/team/web:v2", testReportWeb, "Deployment/web"},
			[]string{"registry.example.com/private:v3", "", "Deployment/private"}),
		"vulnerabilities.csv": testCSV(t, []string{"id", "published", "description"},
			[]string{"CVE-2026-10001", "2026-03-01", "A \"quoted\" text, with a comma\n\nand a blank line"},
			[]string{"CVE-2026-10002", "2026-11-20", "Plain"}),
	}
	for name, rows := range testReportRows {
		files[name] = testCSV(t, testReportHeader, rows...)
	}
	return newCSVFixture(t, files)
}

// cellsFixture serves the file cells.csv with the column cell and the column
// number, which holds the position of the row from 1.
func cellsFixture(t *testing.T, cells ...string) *artifactFixture {
	t.Helper()
	rows := make([][]string, 0, len(cells))
	for i, cell := range cells {
		rows = append(rows, []string{cell, strconv.Itoa(i + 1)})
	}
	return newCSVFixture(t, map[string]string{"cells.csv": testCSV(t, []string{"cell", "number"}, rows...)})
}

// parsedCSVQuery decodes an answer. Keys holds every top-level field, so that
// tests can check for absent ones, and records the rows block read as CSV.
type parsedCSVQuery struct {
	FilesQueried int              `yaml:"filesQueried"`
	RowsScanned  int              `yaml:"rowsScanned"`
	RowsMatched  int              `yaml:"rowsMatched"`
	RowsTotal    int              `yaml:"rowsTotal"`
	Truncated    bool             `yaml:"truncated"`
	NextOffset   int              `yaml:"nextOffset"`
	Rows         string           `yaml:"rows"`
	Unmatched    []map[string]any `yaml:"unmatched"`

	keys    map[string]any
	header  []string
	records [][]string
}

// query calls the handler against the fixture's GitRepository.
func (f *artifactFixture) query(t *testing.T, input queryFluxArtifactCSVInput, wantError bool) string {
	t.Helper()
	g := NewWithT(t)
	input.Kind, input.Namespace, input.Name = "gitrepository", "flux", "src"
	result, _, err := f.manager.HandleQueryFluxArtifactCSV(f.ctx, nil, input)
	g.Expect(err).NotTo(HaveOccurred())
	text := result.Content[0].(*mcp.TextContent).Text
	g.Expect(result.IsError).To(Equal(wantError), text)
	return text
}

// queryRows calls the handler and decodes its answer, first as YAML and then as CSV.
func (f *artifactFixture) queryRows(t *testing.T, input queryFluxArtifactCSVInput) parsedCSVQuery {
	t.Helper()
	g := NewWithT(t)
	text := f.query(t, input, false)
	var parsed parsedCSVQuery
	g.Expect(yamlv3.Unmarshal([]byte(text), &parsed)).To(Succeed())
	g.Expect(yamlv3.Unmarshal([]byte(text), &parsed.keys)).To(Succeed())
	if parsed.Rows != "" {
		records, err := csv.NewReader(strings.NewReader(parsed.Rows)).ReadAll()
		g.Expect(err).NotTo(HaveOccurred())
		parsed.header, parsed.records = records[0], records[1:]
	}
	return parsed
}

// pages follows nextOffset to the end and returns the rows of every page.
func (f *artifactFixture) pages(t *testing.T, input queryFluxArtifactCSVInput) ([][]string, int) {
	t.Helper()
	g := NewWithT(t)
	var records [][]string
	for calls := 1; ; calls++ {
		page := f.queryRows(t, input)
		g.Expect(page.records).NotTo(BeEmpty())
		records = append(records, page.records...)
		if !page.Truncated {
			g.Expect(page.keys).NotTo(HaveKey("nextOffset"))
			g.Expect(records).To(HaveLen(page.RowsTotal))
			return records, calls
		}
		g.Expect(page.NextOffset).To(Equal(len(records)))
		input.Offset = new(float64(page.NextOffset))
	}
}

// column returns the cells of one column of the records.
func column(records [][]string, index int) []string {
	cells := make([]string, 0, len(records))
	for _, record := range records {
		cells = append(cells, record[index])
	}
	return cells
}

func TestQueryArtifactCSVAnswer(t *testing.T) {
	g := NewWithT(t)
	f := newReportFixture(t)
	input := queryFluxArtifactCSVInput{
		Paths: []string{"images/**"},
		Where: []csvCondition{
			{Column: "severity", Op: "=", Values: []string{"critical", "high"}},
			{Column: "state", Op: "=", Value: new("fixed")},
		},
		GroupBy:    []string{"_file", "package", "version", "fix"},
		Aggregates: []csvAggregate{{Op: "count_distinct", Column: "id"}},
		OrderBy:    []csvOrder{{Column: "count", Desc: true}},
		Limit:      new(3.0),
	}
	text := f.query(t, input, false)
	g.Expect(text).To(HavePrefix("source:\n  object: GitRepository/flux/src\n  url: https://git/source\nartifact:\n  revision: main@sha1:abc\n  archiveSize: "))
	g.Expect(text).To(HaveSuffix(`
filesQueried: 2
rowsScanned: 8
rowsMatched: 5
rowsTotal: 4
truncated: true
nextOffset: 3
rows: |
  _file,package,version,fix,count,count_distinct_id
  ` + testReportApp + `,libexample,1.10,1.12,2,2
  ` + testReportApp + `,example-tls,3.0.1,3.0.9,1,1
  ` + testReportWeb + `,libexample,1.1,"1.12, 2.0",1,1
`))
	input.Offset = new(3.0)
	g.Expect(f.query(t, input, false)).To(HaveSuffix(`
rowsTotal: 4
rows: |
  _file,package,version,fix,count,count_distinct_id
  ` + testReportWeb + `,libexample,1.10,1.12,1,1
`))

	// A consumer is resolved to its source, and the answer names both.
	input.Kind, input.Namespace, input.Name = "Kustomization", "apps", "app"
	result, _, err := f.manager.HandleQueryFluxArtifactCSV(f.ctx, nil, input)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.IsError).To(BeFalse())
	g.Expect(result.Content[0].(*mcp.TextContent).Text).To(HavePrefix("consumer:\n  object: Kustomization/apps/app\n  path: ./apps\n  lastAppliedRevision: old\nsource:\n  object: ExternalArtifact/flux/src\n"))
}

func TestQueryArtifactCSVRows(t *testing.T) {
	g := NewWithT(t)
	f := newReportFixture(t)

	// Every column of the header by default, in path order and then in line order.
	all := f.queryRows(t, queryFluxArtifactCSVInput{Paths: []string{"images/**/web/*.csv", "images/**", testReportApp}})
	g.Expect(all.header).To(Equal(testReportHeader))
	g.Expect(all.records).To(Equal(slices.Concat(testReportRows[testReportApp], testReportRows[testReportWeb])))
	g.Expect(all.FilesQueried).To(Equal(2))
	g.Expect([]int{all.RowsScanned, all.RowsMatched, all.RowsTotal}).To(Equal([]int{8, 8, 8}))
	for _, key := range []string{"truncated", "nextOffset", "unmatched", "consumer"} {
		g.Expect(all.keys).NotTo(HaveKey(key))
	}

	// Columns in the order asked for.
	some := f.queryRows(t, queryFluxArtifactCSVInput{Paths: []string{testReportWeb}, Columns: []string{"score", "id"}})
	g.Expect(some.header).To(Equal([]string{"score", "id"}))
	g.Expect(some.records).To(Equal([][]string{{"7.5", "CVE-2026-10002"}, {"9.8", "CVE-2026-10001"}, {"5.3", "CVE-2026-10006"}}))

	// An empty value is a value.
	index := f.queryRows(t, queryFluxArtifactCSVInput{
		Paths: []string{"index.csv"}, Columns: []string{"image"}, Where: []csvCondition{{Column: "file", Op: "=", Value: new("")}},
	})
	g.Expect(index.records).To(Equal([][]string{{"registry.example.com/private:v3"}}))
}

func TestQueryArtifactCSVFileColumn(t *testing.T) {
	g := NewWithT(t)
	f := newReportFixture(t)
	input := queryFluxArtifactCSVInput{
		Paths: []string{"images/**"}, Where: []csvCondition{{Column: "_file", Op: "matches", Value: new("/TEAM/")}},
	}
	parsed := f.queryRows(t, input)
	g.Expect(parsed.header).To(Equal(testReportHeader))
	g.Expect(parsed.records).To(Equal(testReportRows[testReportWeb]))

	input = queryFluxArtifactCSVInput{Paths: []string{"images/**"}, Columns: []string{"id", "_file"}, OrderBy: []csvOrder{{Column: "_file", Desc: true}}, Limit: new(4.0)}
	parsed = f.queryRows(t, input)
	g.Expect(parsed.header).To(Equal([]string{"id", "_file"}))
	g.Expect(column(parsed.records, 1)).To(Equal([]string{testReportWeb, testReportWeb, testReportWeb, testReportApp}))
	g.Expect(column(parsed.records, 0)[:3]).To(Equal(column(testReportRows[testReportWeb], 2)))

	// The files of each vulnerability.
	input = queryFluxArtifactCSVInput{
		Paths: []string{"images/**"}, GroupBy: []string{"id"}, Aggregates: []csvAggregate{{Op: "count_distinct", Column: "_file"}},
		OrderBy: []csvOrder{{Column: "count_distinct__file", Desc: true}}, Limit: new(3.0),
	}
	g.Expect(f.queryRows(t, input).records).To(Equal([][]string{{"CVE-2026-10001", "2", "2"}, {"CVE-2026-10002", "2", "2"}, {"CVE-2026-10003", "1", "1"}}))
}

func TestQueryArtifactCSVConditions(t *testing.T) {
	cells := []string{"2", "10", "1a", "", "1.10", "1.1", "007", "7", "-3", "unknown", "2026-11-20", "2026-03-01", "+1", ".5", "1.", "1e3", " 5"}
	f := cellsFixture(t, cells...)
	for _, tc := range []struct {
		op     string
		value  string
		values []string
		want   []string
	}{
		{op: "=", value: "1.10", want: []string{"1.10"}},
		{op: "=", value: "7", want: []string{"7"}},
		{op: "=", value: "", want: []string{""}},
		{op: "=", value: "UNKNOWN", want: nil},
		{op: "=", values: []string{"1.1", "", "absent"}, want: []string{"", "1.1"}},
		{op: "!=", value: "1.10", want: []string{"2", "10", "1a", "", "1.1", "007", "7", "-3", "unknown", "2026-11-20", "2026-03-01", "+1", ".5", "1.", "1e3", " 5"}},
		{op: "!=", value: "", want: []string{"2", "10", "1a", "1.10", "1.1", "007", "7", "-3", "unknown", "2026-11-20", "2026-03-01", "+1", ".5", "1.", "1e3", " 5"}},
		{op: "!=", values: []string{"2", "10", "1a", "", "007", "7", "-3", "unknown", "+1", ".5", "1.", "1e3", " 5"}, want: []string{"1.10", "1.1", "2026-11-20", "2026-03-01"}},
		// A number matches the cells that are numbers only.
		{op: "<", value: "2", want: []string{"1.10", "1.1", "-3"}},
		{op: "<=", value: "2.0", want: []string{"2", "1.10", "1.1", "-3"}},
		{op: ">", value: "2", want: []string{"10", "007", "7"}},
		{op: ">=", value: "7", want: []string{"10", "007", "7"}},
		{op: "<", value: "-2.5", want: []string{"-3"}},
		// Any other value compares as text, and never matches the empty cell.
		{op: "<", value: "2026-11-20", want: []string{"2", "10", "1a", "1.10", "1.1", "007", "-3", "2026-03-01", "+1", ".5", "1.", "1e3", " 5"}},
		{op: "<=", value: "2026-03-01", want: []string{"2", "10", "1a", "1.10", "1.1", "007", "-3", "2026-03-01", "+1", ".5", "1.", "1e3", " 5"}},
		{op: ">", value: "2026-03-01", want: []string{"7", "unknown", "2026-11-20"}},
		{op: ">=", value: "2026-03-01", want: []string{"7", "unknown", "2026-11-20", "2026-03-01"}},
		{op: ">", value: "+1", want: []string{"2", "10", "1a", "1.10", "1.1", "007", "7", "-3", "unknown", "2026-11-20", "2026-03-01", ".5", "1.", "1e3"}},
		{op: ">=", value: "", want: []string{"2", "10", "1a", "1.10", "1.1", "007", "7", "-3", "unknown", "2026-11-20", "2026-03-01", "+1", ".5", "1.", "1e3", " 5"}},
		{op: "matches", value: "KNOW", want: []string{"unknown"}},
		{op: "matches", value: "^(1|-)", want: []string{"10", "1a", "1.10", "1.1", "-3", "1.", "1e3"}},
		{op: "matches", value: "^$", want: []string{""}},
		{op: "not matches", value: "[0-9]", want: []string{"", "unknown"}},
	} {
		t.Run(tc.op+" "+tc.value, func(t *testing.T) {
			g := NewWithT(t)
			condition := csvCondition{Column: "cell", Op: tc.op, Values: tc.values}
			if tc.values == nil {
				condition.Value = &tc.value
			}
			parsed := f.queryRows(t, queryFluxArtifactCSVInput{Paths: []string{"cells.csv"}, Where: []csvCondition{condition}})
			g.Expect(column(parsed.records, 0)).To(HaveExactElements(tc.want))
			g.Expect(parsed.RowsScanned).To(Equal(len(cells)))
			g.Expect(parsed.RowsMatched).To(Equal(len(tc.want)))
			g.Expect(parsed.RowsTotal).To(Equal(len(tc.want)))
		})
	}

	// All the conditions have to hold.
	parsed := f.queryRows(t, queryFluxArtifactCSVInput{Paths: []string{"cells.csv"}, Where: []csvCondition{
		{Column: "cell", Op: ">", Value: new("1")}, {Column: "cell", Op: "<", Value: new("7")}, {Column: "number", Op: "!=", Value: new("1")},
	}})
	NewWithT(t).Expect(column(parsed.records, 0)).To(Equal([]string{"1.10", "1.1"}))
}

func TestCSVNumber(t *testing.T) {
	g := NewWithT(t)
	for text, want := range map[string]float64{"0": 0, "007": 7, "-1.50": -1.5, "9007199254740993": 9007199254740992} {
		number, ok := csvNumber(text)
		g.Expect(ok).To(BeTrue(), text)
		g.Expect(number).To(Equal(want), text)
	}
	for _, text := range []string{"", "-", ".", "+1", ".5", "1.", "1e3", " 1", "1 ", "1.2.3", "--1", "1_000", "0x10", "inf", "NaN", "٣", strings.Repeat("9", 400)} {
		_, ok := csvNumber(text)
		g.Expect(ok).To(BeFalse(), text)
	}
}

func TestQueryArtifactCSVOrder(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cells []string
		where []csvCondition
		desc  bool
		want  []string
	}{
		{name: "numbers", cells: []string{"10", "", "2", "-1", "2.5"}, want: []string{"-1", "2", "2.5", "10", ""}},
		{name: "numbers descending", cells: []string{"10", "", "2", "-1", "2.5"}, desc: true, want: []string{"10", "2.5", "2", "-1", ""}},
		{name: "dates descending", cells: []string{"2026-03-01", "", "2026-11-20"}, desc: true, want: []string{"2026-11-20", "2026-03-01", ""}},
		{name: "text on the last row", cells: []string{"2", "10", "1a"}, want: []string{"10", "1a", "2"}},
		{
			name: "text on a row that is dropped", cells: []string{"2", "10", "1a"},
			where: []csvCondition{{Column: "cell", Op: "!=", Value: new("1a")}}, want: []string{"2", "10"},
		},
		{name: "equal numbers in line order", cells: []string{"1.0", "2", "1", "01"}, want: []string{"1.0", "1", "01", "2"}},
		{name: "equal numbers in line order descending", cells: []string{"1.0", "2", "1", "01"}, desc: true, want: []string{"2", "1.0", "1", "01"}},
		{name: "integers that are equal as float64", cells: []string{"9007199254740993", "9007199254740992"}, want: []string{"9007199254740993", "9007199254740992"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			f := cellsFixture(t, tc.cells...)
			input := queryFluxArtifactCSVInput{Paths: []string{"cells.csv"}, Where: tc.where, OrderBy: []csvOrder{{Column: "cell", Desc: tc.desc}}}
			g.Expect(column(f.queryRows(t, input).records, 0)).To(Equal(tc.want))
			// The rows that a page drops count for the order of the column.
			input.Limit = new(1.0)
			records, calls := f.pages(t, input)
			g.Expect(column(records, 0)).To(Equal(tc.want))
			g.Expect(calls).To(Equal(len(tc.want)))
		})
	}

	g := NewWithT(t)
	f := newReportFixture(t)
	parsed := f.queryRows(t, queryFluxArtifactCSVInput{
		Paths: []string{"images/**"}, Columns: []string{"package", "score"},
		OrderBy: []csvOrder{{Column: "package"}, {Column: "score", Desc: true}},
	})
	g.Expect(parsed.records).To(Equal([][]string{
		{"example-tls", "2"}, {"example-tls", ""},
		{"libexample", "9.8"}, {"libexample", "9.8"}, {"libexample", "7.5"}, {"libexample", "7.5"},
		{"zlib", "10"}, {"zlib", "5.3"},
	}))
}

func TestQueryArtifactCSVGroups(t *testing.T) {
	g := NewWithT(t)
	f := newReportFixture(t)
	aggregates := []csvAggregate{
		{Op: "count_distinct", Column: "fix"}, {Op: "sum", Column: "score"}, {Op: "min", Column: "score"}, {Op: "max", Column: "score"},
	}
	parsed := f.queryRows(t, queryFluxArtifactCSVInput{Paths: []string{"images/**"}, GroupBy: []string{"package"}, Aggregates: aggregates})
	g.Expect(parsed.header).To(Equal([]string{"package", "count", "count_distinct_fix", "sum_score", "min_score", "max_score"}))
	g.Expect(parsed.records).To(Equal([][]string{
		{"example-tls", "2", "1", "2", "2", "2"},
		{"libexample", "4", "2", "34.6", "7.5", "9.8"},
		{"zlib", "2", "1", "15.3", "5.3", "10"},
	}))

	// Without group_by all the rows are one group. The sum is the exact one, with
	// the digits of its most precise cell, where adding floats alone is not.
	exact, sum, decimals := new(big.Rat), 0.0, 0
	for _, row := range slices.Concat(testReportRows[testReportApp], testReportRows[testReportWeb]) {
		if score := row[6]; score != "" {
			number, err := strconv.ParseFloat(score, 64)
			g.Expect(err).NotTo(HaveOccurred())
			sum += number
			cell, ok := new(big.Rat).SetString(score)
			g.Expect(ok).To(BeTrue())
			exact.Add(exact, cell)
			_, fraction, _ := strings.Cut(score, ".")
			decimals = max(decimals, len(fraction))
		}
	}
	want := exact.FloatString(decimals)
	g.Expect(strconv.FormatFloat(sum, 'f', -1, 64)).NotTo(Equal(want))
	parsed = f.queryRows(t, queryFluxArtifactCSVInput{Paths: []string{"images/**"}, Aggregates: aggregates})
	g.Expect(parsed.header).To(Equal([]string{"count", "count_distinct_fix", "sum_score", "min_score", "max_score"}))
	g.Expect(parsed.records).To(Equal([][]string{{"8", "4", want, "2", "10"}}))
	g.Expect(parsed.RowsTotal).To(Equal(1))

	// The columns of the answer sort by their own cells.
	for _, tc := range []struct {
		order []csvOrder
		want  []string
	}{
		{[]csvOrder{{Column: "sum_score"}}, []string{"example-tls", "zlib", "libexample"}},
		{[]csvOrder{{Column: "max_score", Desc: true}}, []string{"zlib", "libexample", "example-tls"}},
		{[]csvOrder{{Column: "count"}, {Column: "package", Desc: true}}, []string{"zlib", "example-tls", "libexample"}},
		{[]csvOrder{{Column: "count"}}, []string{"example-tls", "zlib", "libexample"}},
	} {
		parsed = f.queryRows(t, queryFluxArtifactCSVInput{Paths: []string{"images/**"}, GroupBy: []string{"package"}, Aggregates: aggregates, OrderBy: tc.order})
		g.Expect(column(parsed.records, 0)).To(Equal(tc.want))
	}
}

func TestQueryArtifactCSVGroupKeys(t *testing.T) {
	g := NewWithT(t)
	f := newCSVFixture(t, map[string]string{"a.csv": "n,x,y\n1.0,ab,c\n01,a,bc\n1,ab,c\n10,,abc\n2,abc,\n1,ab,c\n,ab,c\n"})
	parsed := f.queryRows(t, queryFluxArtifactCSVInput{Paths: []string{"a.csv"}, GroupBy: []string{"n"}})
	g.Expect(parsed.records).To(Equal([][]string{{"", "1"}, {"01", "1"}, {"1", "2"}, {"1.0", "1"}, {"10", "1"}, {"2", "1"}}))

	// Equal numbers are in the text order of the group, and the empty cell is last.
	input := queryFluxArtifactCSVInput{Paths: []string{"a.csv"}, GroupBy: []string{"n"}, OrderBy: []csvOrder{{Column: "n"}}}
	g.Expect(column(f.queryRows(t, input).records, 0)).To(Equal([]string{"01", "1", "1.0", "2", "10", ""}))
	input.OrderBy[0].Desc = true
	g.Expect(column(f.queryRows(t, input).records, 0)).To(Equal([]string{"10", "2", "01", "1", "1.0", ""}))

	// Cells with the same text when joined are different groups.
	parsed = f.queryRows(t, queryFluxArtifactCSVInput{Paths: []string{"a.csv"}, GroupBy: []string{"x", "y"}})
	g.Expect(parsed.records).To(Equal([][]string{{"", "abc", "1"}, {"a", "bc", "1"}, {"ab", "c", "4"}, {"abc", "", "1"}}))

	parsed = f.queryRows(t, queryFluxArtifactCSVInput{Paths: []string{"a.csv"}, Aggregates: []csvAggregate{{Op: "count_distinct", Column: "n"}}})
	g.Expect(parsed.records).To(Equal([][]string{{"7", "6"}}))
}

func TestQueryArtifactCSVAggregateValues(t *testing.T) {
	aggregates := []csvAggregate{{Op: "sum", Column: "v"}, {Op: "min", Column: "v"}, {Op: "max", Column: "v"}}
	for _, tc := range []struct {
		name, text string
		where      []csvCondition
		want       [][]string
	}{
		{"decimals", "g,v\na,0.1\na,0.2\n", nil, [][]string{{"a", "2", "0.3", "0.1", "0.2"}}},
		{"integers", "g,v\na,7\na,-3\na,10\n", nil, [][]string{{"a", "3", "14", "-3", "10"}}},
		{"trailing zeros", "g,v\na,1.50\na,1.50\n", nil, [][]string{{"a", "2", "3.00", "1.50", "1.50"}}},
		{"digits of each group", "g,v\na,1\na,0.25\na,x.1234\nb,2\n", nil, [][]string{{"a", "3", "1.25", "0.25", "x.1234"}, {"b", "1", "2", "2", "2"}}},
		{"zero from below", "g,v\na,0.3\na,-0.1\na,-0.2\n", nil, [][]string{{"a", "3", "0.0", "-0.2", "0.3"}}},
		{"no exponent", "g,v\na,10000000000000000000000\nb,0.00000001\n", nil, [][]string{
			{"a", "1", "10000000000000000000000", "10000000000000000000000", "10000000000000000000000"},
			{"b", "1", "0.00000001", "0.00000001", "0.00000001"},
		}},
		{"no value", "g,v\na,\na,\nb,x\n", nil, [][]string{{"a", "2", "", "", ""}, {"b", "1", "", "x", "x"}}},
		{"not a number", "g,v\na,+1\na,.5\na,1.\na,1e3\na,4\n", nil, [][]string{{"a", "5", "4", "+1", "4"}}},
		{"first of equal numbers", "g,v\na,1.0\na,1\na,01\n", nil, [][]string{{"a", "3", "3.0", "1.0", "1.0"}}},
		{"text on the last row", "g,v\na,2\na,10\na,1a\n", nil, [][]string{{"a", "3", "12", "10", "2"}}},
		{"text in another group", "g,v\na,2\na,10\nb,x\n", nil, [][]string{{"a", "2", "12", "10", "2"}, {"b", "1", "", "x", "x"}}},
		{
			"text on a row that is dropped", "g,v\na,2\na,10\nb,x\n",
			[]csvCondition{{Column: "g", Op: "=", Value: new("a")}}, [][]string{{"a", "2", "12", "2", "10"}},
		},
		{"integers above 2^53", "g,v\na,9007199254740993\na,9007199254740992\n", nil, [][]string{{"a", "2", "18014398509481984", "9007199254740993", "9007199254740993"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCSVFixture(t, map[string]string{"a.csv": tc.text})
			parsed := f.queryRows(t, queryFluxArtifactCSVInput{Paths: []string{"a.csv"}, Where: tc.where, GroupBy: []string{"g"}, Aggregates: aggregates})
			NewWithT(t).Expect(parsed.records).To(Equal(tc.want))
		})
	}

	// The min and the max of groups sort as a column of their own.
	f := newCSVFixture(t, map[string]string{"a.csv": "g,v\na,2\nb,10\nc,\n"})
	parsed := f.queryRows(t, queryFluxArtifactCSVInput{
		Paths: []string{"a.csv"}, GroupBy: []string{"g"}, Aggregates: aggregates, OrderBy: []csvOrder{{Column: "max_v", Desc: true}},
	})
	NewWithT(t).Expect(column(parsed.records, 0)).To(Equal([]string{"b", "a", "c"}))
}

func TestQueryArtifactCSVEmptyAnswers(t *testing.T) {
	g := NewWithT(t)
	f := newCSVFixture(t, map[string]string{"a.csv": "g,v\na,1\n", "header.csv": "g,v"})
	none := []csvCondition{{Column: "g", Op: "=", Value: new("absent")}}
	aggregates := []csvAggregate{{Op: "count_distinct", Column: "g"}, {Op: "sum", Column: "v"}, {Op: "min", Column: "v"}}
	const noGroup = "  count,count_distinct_g,sum_v,min_v\n  0,0,,\n"
	for _, tc := range []struct {
		name   string
		input  queryFluxArtifactCSVInput
		counts string
		rows   string
	}{
		{"no row matches", queryFluxArtifactCSVInput{Paths: []string{"a.csv"}, Where: none}, "1 1 0 0", "  g,v\n"},
		{"no row matches, sorted", queryFluxArtifactCSVInput{Paths: []string{"a.csv"}, Where: none, OrderBy: []csvOrder{{Column: "v"}}}, "1 1 0 0", "  g,v\n"},
		{"no row matches, groups", queryFluxArtifactCSVInput{Paths: []string{"a.csv"}, Where: none, GroupBy: []string{"g"}}, "1 1 0 0", "  g,count\n"},
		{"no row matches, one group", queryFluxArtifactCSVInput{Paths: []string{"a.csv"}, Where: none, Aggregates: aggregates}, "1 1 0 1", noGroup},
		{"header line alone", queryFluxArtifactCSVInput{Paths: []string{"header.csv"}}, "1 0 0 0", "  g,v\n"},
		{"header line alone, one group", queryFluxArtifactCSVInput{Paths: []string{"header.csv"}, Aggregates: aggregates}, "1 0 0 1", noGroup},
		{"offset at the end", queryFluxArtifactCSVInput{Paths: []string{"*.csv"}, Offset: new(1.0)}, "2 1 1 1", "  g,v\n"},
		{"offset past the end, sorted", queryFluxArtifactCSVInput{Paths: []string{"*.csv"}, Offset: new(9.0), OrderBy: []csvOrder{{Column: "v"}}}, "2 1 1 1", "  g,v\n"},
		{"offset past the group", queryFluxArtifactCSVInput{Paths: []string{"*.csv"}, Offset: new(1.0), GroupBy: []string{"g"}}, "2 1 1 1", "  g,count\n"},
	} {
		n := strings.Fields(tc.counts)
		g.Expect(f.query(t, tc.input, false)).To(HaveSuffix(fmt.Sprintf(
			"\nfilesQueried: %s\nrowsScanned: %s\nrowsMatched: %s\nrowsTotal: %s\nrows: |\n%s", n[0], n[1], n[2], n[3], tc.rows)), tc.name)
	}

	// No file is selected.
	parsed := f.queryRows(t, queryFluxArtifactCSVInput{Paths: []string{"b.csv", "dir/*.csv"}, Aggregates: aggregates})
	g.Expect(parsed.keys).To(HaveKeyWithValue("filesQueried", 0))
	g.Expect(parsed.keys).NotTo(HaveKey("rows"))
	g.Expect(entryValues(parsed.Unmatched, "path")).To(Equal([]any{"b.csv", "dir/*.csv"}))

	// A path without a file does not hide the rows of the others.
	parsed = f.queryRows(t, queryFluxArtifactCSVInput{Paths: []string{"a.csv", "heder.csv"}})
	g.Expect(parsed.records).To(Equal([][]string{{"a", "1"}}))
	g.Expect(parsed.Unmatched).To(Equal([]map[string]any{{"path": "heder.csv", "suggestions": []any{"header.csv", "a.csv"}}}))
}

// entryValues returns the values of one key of the entries.
func entryValues(entries []map[string]any, key string) []any {
	values := make([]any, 0, len(entries))
	for _, entry := range entries {
		values = append(values, entry[key])
	}
	return values
}

// TestQueryArtifactCSVPages compares the pages that nextOffset leads to with a
// reference order computed from the rows of the fixture.
func TestQueryArtifactCSVPages(t *testing.T) {
	// The numbers repeat, with several texts for the same one, and some are empty.
	texts := []string{"%d", "%d.0", "0%d", ""}
	files := map[string]string{}
	const fileCount, rowCount = 3, 70
	rows := make([][]string, 0, fileCount*rowCount)
	for file := range fileCount {
		fileRows := make([][]string, 0, rowCount)
		for i := range rowCount {
			score := texts[i%len(texts)]
			if score != "" {
				score = fmt.Sprintf(score, (i*7+file)%5)
			}
			fileRows = append(fileRows, []string{score, fmt.Sprintf("p%d", i%3), strconv.Itoa(file*rowCount + i)})
		}
		files[fmt.Sprintf("%d.csv", file)] = testCSV(t, []string{"score", "package", "number"}, fileRows...)
		rows = append(rows, fileRows...)
	}
	// byScore orders two cells as numbers, with the empty ones last.
	byScore := func(a, b string, desc bool) int {
		if a == "" || b == "" {
			return cmp.Compare(len(b), len(a)) * min(len(a)+len(b), 1)
		}
		x, errX := strconv.ParseFloat(a, 64)
		y, errY := strconv.ParseFloat(b, 64)
		NewWithT(t).Expect([]error{errX, errY}).To(Equal([]error{nil, nil}))
		if desc {
			x, y = y, x
		}
		return cmp.Compare(x, y)
	}
	groups := map[[2]string]int{}
	for _, row := range rows {
		groups[[2]string{row[0], row[1]}]++
	}
	groupRows := make([][]string, 0, len(groups))
	for key, count := range groups {
		groupRows = append(groupRows, []string{key[0], key[1], strconv.Itoa(count)})
	}
	slices.SortFunc(groupRows, slices.Compare)

	f := newCSVFixture(t, files)
	for _, tc := range []struct {
		name    string
		input   queryFluxArtifactCSVInput
		rows    [][]string
		compare func(a, b []string) int
	}{
		{"rows", queryFluxArtifactCSVInput{}, rows, nil},
		{
			"rows by score", queryFluxArtifactCSVInput{OrderBy: []csvOrder{{Column: "score"}}}, rows,
			func(a, b []string) int { return byScore(a[0], b[0], false) },
		},
		{
			"rows by package and score descending",
			queryFluxArtifactCSVInput{OrderBy: []csvOrder{{Column: "package"}, {Column: "score", Desc: true}}}, rows,
			func(a, b []string) int {
				return cmp.Or(strings.Compare(a[1], b[1]), byScore(a[0], b[0], true))
			},
		},
		{"groups", queryFluxArtifactCSVInput{GroupBy: []string{"score", "package"}}, groupRows, nil},
		{
			"groups by score descending", queryFluxArtifactCSVInput{GroupBy: []string{"score", "package"}, OrderBy: []csvOrder{{Column: "score", Desc: true}}}, groupRows,
			func(a, b []string) int { return byScore(a[0], b[0], true) },
		},
		{
			"groups by count", queryFluxArtifactCSVInput{GroupBy: []string{"score", "package"}, OrderBy: []csvOrder{{Column: "count"}}}, groupRows,
			func(a, b []string) int { return byScore(a[2], b[2], false) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			want := slices.Clone(tc.rows)
			if tc.compare != nil {
				slices.SortStableFunc(want, tc.compare)
			}
			for _, limit := range []float64{1, 7, 500} {
				tc.input.Paths, tc.input.Limit, tc.input.Offset = []string{"*.csv"}, &limit, nil
				records, calls := f.pages(t, tc.input)
				g.Expect(records).To(Equal(want))
				g.Expect(calls).To(Equal(int(math.Ceil(float64(len(want)) / limit))))
			}
		})
	}
}

func TestQueryArtifactCSVHighestOffset(t *testing.T) {
	var text strings.Builder
	text.WriteString("number,tie\n")
	const total = csvOffsetLimit + 600
	for i := range total {
		fmt.Fprintf(&text, "%d,%d\n", total-i, i%2)
	}
	f := newCSVFixture(t, map[string]string{"a.csv": text.String()})
	for name, tc := range map[string]struct {
		input queryFluxArtifactCSVInput
		// first returns the number of the row at an offset.
		first func(offset int) int
	}{
		"line order": {queryFluxArtifactCSVInput{}, func(offset int) int { return total - offset }},
		"sorted":     {queryFluxArtifactCSVInput{OrderBy: []csvOrder{{Column: "number"}}}, func(offset int) int { return offset + 1 }},
		"groups":     {queryFluxArtifactCSVInput{GroupBy: []string{"number", "tie"}, OrderBy: []csvOrder{{Column: "number"}}}, func(offset int) int { return offset + 1 }},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			input := tc.input
			input.Paths, input.Limit, input.Offset = []string{"a.csv"}, new(500.0), new(float64(csvOffsetLimit-500))
			before := f.queryRows(t, input)
			g.Expect(before.records).To(HaveLen(500))
			g.Expect(before.records[0][0]).To(Equal(strconv.Itoa(tc.first(csvOffsetLimit - 500))))
			g.Expect(before.Truncated).To(BeTrue())
			g.Expect(before.NextOffset).To(Equal(csvOffsetLimit))

			input.Offset = new(float64(before.NextOffset))
			last := f.queryRows(t, input)
			g.Expect(last.records).To(HaveLen(500))
			g.Expect(last.records[0][0]).To(Equal(strconv.Itoa(tc.first(csvOffsetLimit))))
			g.Expect(last.records[499][0]).To(Equal(strconv.Itoa(tc.first(csvOffsetLimit + 499))))
			g.Expect(last.Truncated).To(BeTrue())
			g.Expect(last.keys).NotTo(HaveKey("nextOffset"))
			g.Expect(last.RowsTotal).To(Equal(total))
		})
	}
}

func TestQueryArtifactCSVAnswerLimit(t *testing.T) {
	g := NewWithT(t)
	// Cells with line breaks and blank lines, whose indentation counts too.
	rows := make([][]string, 0, 400)
	for i := range cap(rows) {
		rows = append(rows, []string{strconv.Itoa(i), strings.Repeat("a\n\nb\n", i%60)})
	}
	f := newCSVFixture(t, map[string]string{"a.csv": testCSV(t, []string{"number", "text"}, rows...)})
	input := queryFluxArtifactCSVInput{Paths: []string{"a.csv"}, Limit: new(500.0)}
	text := f.query(t, input, false)
	_, block, found := strings.Cut(text, "\nrows: |\n")
	g.Expect(found).To(BeTrue())
	size := len("rows: |\n") + len(block)
	page := f.queryRows(t, input)
	g.Expect(page.Truncated).To(BeTrue())
	g.Expect(page.NextOffset).To(Equal(len(page.records)))
	g.Expect(page.records).To(Equal(rows[:len(page.records)]))
	// The next row is the first one that does not fit.
	input.Offset, input.Limit = new(float64(page.NextOffset)), new(1.0)
	_, next, _ := strings.Cut(f.query(t, input, false), "\nrows: |\n  number,text\n")
	g.Expect(size).To(BeNumerically("<=", artifactContentLimit))
	g.Expect(size + len(next)).To(BeNumerically(">", artifactContentLimit))

	input.Offset, input.Limit = nil, new(500.0)
	records, calls := f.pages(t, input)
	g.Expect(records).To(Equal(rows))
	g.Expect(calls).To(BeNumerically(">", 1))
}

func TestQueryArtifactCSVRowOverLimit(t *testing.T) {
	g := NewWithT(t)
	// The longest cell that fits with the header line.
	longest := artifactContentLimit - len("rows: |\n  text\n  \n")
	f := newCSVFixture(t, map[string]string{
		"fits.csv":    testCSV(t, []string{"text"}, []string{strings.Repeat("x", longest)}),
		"large.csv":   testCSV(t, []string{"text"}, []string{"a\nb"}, []string{strings.Repeat("x", longest+1)}, []string{"c"}),
		"wide.csv":    strings.Repeat("h", artifactContentLimit) + ",b\n",
		"widerow.csv": strings.Repeat("h", artifactContentLimit) + "\n1\n",
	})
	g.Expect(f.queryRows(t, queryFluxArtifactCSVInput{Paths: []string{"fits.csv"}}).records).To(Equal([][]string{{strings.Repeat("x", longest)}}))

	// The answer ends before the row, and the next call reports it.
	input := queryFluxArtifactCSVInput{Paths: []string{"large.csv"}}
	page := f.queryRows(t, input)
	g.Expect(page.records).To(Equal([][]string{{"a\nb"}}))
	g.Expect(page.NextOffset).To(Equal(1))
	input.Offset = new(1.0)
	g.Expect(f.query(t, input, true)).To(Equal("GitRepository/flux/src: large.csv: record on line 4 does not fit in one answer; return fewer columns"))
	input = queryFluxArtifactCSVInput{Paths: []string{"large.csv"}, GroupBy: []string{"text"}, Offset: new(2.0)}
	g.Expect(f.query(t, input, true)).To(Equal("GitRepository/flux/src: a group does not fit in one answer; group by fewer columns"))
	// The header line is reported with and without rows.
	for _, name := range []string{"wide.csv", "widerow.csv"} {
		g.Expect(f.query(t, queryFluxArtifactCSVInput{Paths: []string{name}}, true)).
			To(Equal("GitRepository/flux/src: the header line does not fit in one answer; return fewer columns"))
	}
}

func TestQueryArtifactCSVRoundTrip(t *testing.T) {
	g := NewWithT(t)
	rows := [][]string{
		{"a,b", `say "hi"`, " spaces "},
		{"line\nbreak", "\n\nblank lines\n \n", "\ttab\t"},
		{"", "", ""},
		{"# not a comment", "- item: |", "'quote"},
		{"  two spaces\n    four", "ends with a line feed\n", "é ✓"},
		{"---", "...", `\.`},
	}
	header := []string{" first", "second, quoted", "third"}
	f := newCSVFixture(t, map[string]string{"a.csv": testCSV(t, header, rows...)})
	parsed := f.queryRows(t, queryFluxArtifactCSVInput{Paths: []string{"a.csv"}})
	g.Expect(parsed.header).To(Equal(header))
	g.Expect(parsed.records).To(Equal(rows))

	// A record of one empty cell is not an empty line.
	for i, name := range header {
		parsed = f.queryRows(t, queryFluxArtifactCSVInput{Paths: []string{"a.csv"}, Columns: []string{name}})
		g.Expect(column(parsed.records, 0)).To(Equal(column(rows, i)))
	}

	// What the loader does to the text: no byte order mark and no CRLF.
	f = newCSVFixture(t, map[string]string{"a.csv": "\uFEFFa,\"b\"\r\n1,\"x\r\ny\"\r\n", "b.csv": "a,b\n2,z"})
	parsed = f.queryRows(t, queryFluxArtifactCSVInput{Paths: []string{"*.csv"}})
	g.Expect(parsed.header).To(Equal([]string{"a", "b"}))
	g.Expect(parsed.records).To(Equal([][]string{{"1", "x\ny"}, {"2", "z"}}))
}

func TestQueryArtifactCSVValidation(t *testing.T) {
	paths := []string{"index.csv"}
	where := func(c csvCondition) queryFluxArtifactCSVInput {
		return queryFluxArtifactCSVInput{Paths: paths, Where: []csvCondition{{Column: "image", Op: "=", Value: new("x")}, c}}
	}
	f := newReportFixture(t)
	for _, tc := range []struct {
		input queryFluxArtifactCSVInput
		err   string
	}{
		{queryFluxArtifactCSVInput{}, "paths are required"},
		{queryFluxArtifactCSVInput{Paths: []string{}}, "paths are required"},
		{queryFluxArtifactCSVInput{Paths: make([]string, 101)}, "at most 100 paths are allowed"},
		{queryFluxArtifactCSVInput{Paths: paths, Where: make([]csvCondition, 21)}, "at most 20 where conditions are allowed"},
		{queryFluxArtifactCSVInput{Paths: paths, GroupBy: make([]string, 11)}, "at most 10 group_by columns are allowed"},
		{queryFluxArtifactCSVInput{Paths: paths, Aggregates: make([]csvAggregate, 11)}, "at most 10 aggregates are allowed"},
		{queryFluxArtifactCSVInput{Paths: paths, OrderBy: make([]csvOrder, 6)}, "at most 5 order_by columns are allowed"},
		{queryFluxArtifactCSVInput{Paths: paths, Limit: new(0.0)}, "limit must be an integer between 1 and 500"},
		{queryFluxArtifactCSVInput{Paths: paths, Limit: new(501.0)}, "limit must be an integer between 1 and 500"},
		{queryFluxArtifactCSVInput{Paths: paths, Limit: new(1.5)}, "limit must be an integer between 1 and 500"},
		{queryFluxArtifactCSVInput{Paths: paths, Offset: new(-1.0)}, "offset must be an integer between 0 and 10000"},
		{queryFluxArtifactCSVInput{Paths: paths, Offset: new(10001.0)}, "offset must be an integer between 0 and 10000"},
		{queryFluxArtifactCSVInput{Paths: paths, Columns: []string{"image"}, GroupBy: []string{"image"}}, "columns cannot be combined with group_by or aggregates"},
		{queryFluxArtifactCSVInput{Paths: paths, Columns: []string{"image"}, Aggregates: []csvAggregate{{Op: "sum", Column: "image"}}}, "columns cannot be combined with group_by or aggregates"},
		{where(csvCondition{Op: "=", Value: new("")}), "where[1]: column is required"},
		{where(csvCondition{Column: "image", Op: "like", Value: new("")}), "where[1]: unknown op like"},
		{where(csvCondition{Column: "image", Op: "="}), "where[1]: value or values is required"},
		{where(csvCondition{Column: "image", Op: "=", Values: []string{}}), "where[1]: value or values is required"},
		{where(csvCondition{Column: "image", Op: "=", Value: new(""), Values: []string{"a"}}), "where[1]: set value or values, not both"},
		{where(csvCondition{Column: "image", Op: "<", Values: []string{"a"}}), "where[1]: values needs the op = or !="},
		{where(csvCondition{Column: "image", Op: "not matches", Values: []string{"a"}}), "where[1]: values needs the op = or !="},
		{where(csvCondition{Column: "image", Op: "=", Values: make([]string, 1001)}), "where[1]: at most 1000 values are allowed"},
		{where(csvCondition{Column: "image", Op: "matches", Value: new("a(")}), "where[1]: invalid expression: error parsing regexp: missing closing ): `(?i)a(`"},
		{queryFluxArtifactCSVInput{Paths: paths, Aggregates: []csvAggregate{{Op: "sum"}}}, "aggregates[0]: column is required"},
		{queryFluxArtifactCSVInput{Paths: paths, Aggregates: []csvAggregate{{Op: "avg", Column: "image"}}}, "aggregates[0]: unknown op avg"},
		{queryFluxArtifactCSVInput{Paths: paths, OrderBy: []csvOrder{{Column: "image"}, {}}}, "order_by[1]: column is required"},
		{queryFluxArtifactCSVInput{Paths: paths, OrderBy: []csvOrder{{Column: "image"}, {Column: "image", Desc: true}}}, "order_by[1]: column image is listed twice"},
	} {
		NewWithT(t).Expect(f.query(t, tc.input, true)).To(Equal("GitRepository/flux/src: " + tc.err))
	}
	result, _, err := f.manager.HandleQueryFluxArtifactCSV(f.ctx, nil, queryFluxArtifactCSVInput{Kind: "ConfigMap", Namespace: "flux", Name: "src", Paths: paths})
	g := NewWithT(t)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.IsError).To(BeTrue())
	g.Expect(result.Content[0].(*mcp.TextContent).Text).To(Equal("unsupported kind ConfigMap"))
	g.Expect(f.requests.Load()).To(BeZero())

	// The bounds themselves are allowed.
	input := queryFluxArtifactCSVInput{Paths: slices.Repeat(paths, 100), Limit: new(500.0), Offset: new(10000.0)}
	input.Where = slices.Repeat([]csvCondition{{Column: "image", Op: "!=", Values: make([]string, 1000)}}, 20)
	g.Expect(f.queryRows(t, input).RowsMatched).To(Equal(3))
}

func TestQueryArtifactCSVFileErrors(t *testing.T) {
	const headerColumns = "image, file, workloads, _file"
	f := newArtifactFixtureWith(t, buildTestArchive(t, []testArchiveFile{
		{"index.csv", "image,file,workloads\na,b,c\n", tar.TypeReg},
		{"a.csv", "a,b\n1,2\n", tar.TypeReg},
		{"quoted.csv", "a,\"b\"\n3,4\n", tar.TypeReg},
		{"order.csv", "b,a\n", tar.TypeReg},
		{"name.csv", "a,c\n", tar.TypeReg},
		{"longer.csv", "a,b,c\n", tar.TypeReg},
		{"binary.csv", "a\x00", tar.TypeReg},
		{"cr.csv", "a\rb\r", tar.TypeReg},
		{"link.csv", "", tar.TypeSymlink},
		{"empty.csv", "", tar.TypeReg},
		{"blank.csv", "\n\n", tar.TypeReg},
		{"header.csv", "a,b\"\n", tar.TypeReg},
		{"quote.csv", "a,b\n1,2\n3,x\"y\n", tar.TypeReg},
		{"short.csv", "a,b\n\"1\n1\",2\n3\n", tar.TypeReg},
		{"long.csv", "a,b\n1,2,3\n", tar.TypeReg},
		{"noname.csv", "a,\n", tar.TypeReg},
		{"twice.csv", "a,b,a\n", tar.TypeReg},
		{"reserved.csv", "a,_file\n", tar.TypeReg},
		{"counted.csv", "count,sum_x,x\n1,2,3\n", tar.TypeReg},
		{"huge.csv", "n\n" + strings.Repeat("1"+strings.Repeat("0", 308)+"\n", 2), tar.TypeReg},
		{"dir/x.csv", "a\n", tar.TypeReg},
	}))
	file := func(names ...string) queryFluxArtifactCSVInput { return queryFluxArtifactCSVInput{Paths: names} }
	condition := csvCondition{Column: "image", Op: "=", Value: new("x")}
	for _, tc := range []struct {
		input queryFluxArtifactCSVInput
		err   string
	}{
		{file("a.csv", "dir/["), "invalid pattern dir/["},
		{file("dir"), "dir is a directory; list it with list_flux_artifact_files"},
		{file("binary.csv"), "binary.csv: binary file"},
		{file("cr.csv"), "cr.csv: binary file"},
		{file("link.csv"), "link.csv: symlink"},
		{file("empty.csv"), "empty.csv: empty file"},
		{file("blank.csv"), "blank.csv: empty file"},
		{file("header.csv"), "header.csv: invalid CSV: parse error on line 1, column 4: " + csv.ErrBareQuote.Error()},
		{file("quote.csv"), "quote.csv: invalid CSV: parse error on line 3, column 4: " + csv.ErrBareQuote.Error()},
		{file("short.csv"), "short.csv: invalid CSV: record on line 4: wrong number of fields"},
		{file("long.csv"), "long.csv: invalid CSV: record on line 2: wrong number of fields"},
		{file("noname.csv"), "noname.csv: header has an empty column name"},
		{file("twice.csv"), "twice.csv: header has column a twice"},
		{file("reserved.csv"), "reserved.csv: header has a column named _file"},
		{file("order.csv", "a.csv"), "a.csv and order.csv: different headers"},
		{file("a.csv", "name.csv"), "a.csv and name.csv: different headers"},
		{file("a.csv", "longer.csv"), "a.csv and longer.csv: different headers"},
		{queryFluxArtifactCSVInput{Paths: []string{"index.csv"}, Where: []csvCondition{condition, {Column: "Image", Op: "=", Value: new("")}}}, "where[1]: unknown column Image; columns: " + headerColumns},
		{queryFluxArtifactCSVInput{Paths: []string{"index.csv"}, Columns: []string{"image", "x"}}, "columns: unknown column x; columns: " + headerColumns},
		{queryFluxArtifactCSVInput{Paths: []string{"index.csv"}, GroupBy: []string{"count"}}, "group_by: unknown column count; columns: " + headerColumns},
		{queryFluxArtifactCSVInput{Paths: []string{"index.csv"}, Aggregates: []csvAggregate{{Op: "sum", Column: "image"}, {Op: "max", Column: "x"}}}, "aggregates[1]: unknown column x; columns: " + headerColumns},
		{queryFluxArtifactCSVInput{Paths: []string{"index.csv"}, OrderBy: []csvOrder{{Column: "image"}, {Column: "_file"}}}, "order_by[1]: unknown column _file; columns of the answer: image, file, workloads"},
		{queryFluxArtifactCSVInput{Paths: []string{"index.csv"}, GroupBy: []string{"image"}, Aggregates: []csvAggregate{{Op: "min", Column: "file"}}, OrderBy: []csvOrder{{Column: "file"}}}, "order_by[0]: unknown column file; columns of the answer: image, count, min_file"},
		{queryFluxArtifactCSVInput{Paths: []string{"index.csv"}, Columns: []string{"image", "image"}}, "column image is in the answer twice"},
		{queryFluxArtifactCSVInput{Paths: []string{"counted.csv"}, GroupBy: []string{"count"}}, "column count is in the answer twice"},
		{queryFluxArtifactCSVInput{Paths: []string{"counted.csv"}, GroupBy: []string{"sum_x"}, Aggregates: []csvAggregate{{Op: "sum", Column: "x"}}}, "column sum_x is in the answer twice"},
		{queryFluxArtifactCSVInput{Paths: []string{"huge.csv"}, Aggregates: []csvAggregate{{Op: "count_distinct", Column: "n"}, {Op: "sum", Column: "n"}}}, "aggregates[1]: sum of column n is out of range"},
	} {
		NewWithT(t).Expect(f.query(t, tc.input, true)).To(Equal("GitRepository/flux/src: " + tc.err))
	}

	// A record that does not parse fails the call also after the page is full.
	input := file("quote.csv")
	input.Limit = new(1.0)
	NewWithT(t).Expect(f.query(t, input, true)).To(HavePrefix("GitRepository/flux/src: quote.csv: invalid CSV: "))
	// Headers that differ by their quotes only are the same.
	NewWithT(t).Expect(f.queryRows(t, file("quoted.csv", "a.csv")).records).To(Equal([][]string{{"1", "2"}, {"3", "4"}}))
}

func TestQueryArtifactCSVMemoryLimits(t *testing.T) {
	g := NewWithT(t)
	// numbers returns a file with the integers from 0 up to n, each on two rows.
	numbers := func(n int) map[string]archiveFile {
		var text strings.Builder
		text.WriteString("half,n\n")
		for i := range n {
			for range 2 {
				text.WriteString(strconv.Itoa(i%2) + "," + strconv.Itoa(i) + "\n")
			}
		}
		return map[string]archiveFile{"a.csv": {text: text.String()}}
	}
	run := func(n int, input queryFluxArtifactCSVInput) (int, error) {
		input.Paths = []string{"a.csv"}
		q, err := input.query()
		g.Expect(err).NotTo(HaveOccurred())
		var result csvQueryResult
		err = q.run(t.Context(), numbers(n), input.Paths, &result)
		return result.RowsTotal, err
	}
	groups := queryFluxArtifactCSVInput{GroupBy: []string{"n"}}
	total, err := run(100000, groups)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(total).To(Equal(100000))
	_, err = run(100001, groups)
	g.Expect(err).To(MatchError("more than 100000 groups; add conditions or group by fewer columns"))

	// The values of all the groups count together.
	distinct := queryFluxArtifactCSVInput{GroupBy: []string{"half"}, Aggregates: []csvAggregate{{Op: "count_distinct", Column: "n"}}}
	total, err = run(1000000, distinct)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(total).To(Equal(2))
	_, err = run(1000001, distinct)
	g.Expect(err).To(MatchError("more than 1000000 distinct values; add conditions or group by fewer columns"))
}

func TestQueryArtifactCSVKeptRowsLimit(t *testing.T) {
	const limitErr = "the rows to sort need more than 64 MiB; return fewer columns, add conditions or lower the offset"
	// table returns a file with the columns key, text and as many empty ones as
	// needed. The keys have 5 digits and go down to 0, so that in the order of
	// the key every row comes before the ones read earlier.
	table := func(rows, columns int, text func(key int) string) string {
		var b strings.Builder
		b.WriteString("key,text")
		for i := 2; i < columns; i++ {
			fmt.Fprintf(&b, ",c%d", i)
		}
		b.WriteString("\n")
		for key := rows - 1; key >= 0; key-- {
			fmt.Fprintf(&b, "%05d,%s%s\n", key, text(key), strings.Repeat(",", columns-2))
		}
		return b.String()
	}
	// The cells of a row of 1023 columns with a text of 27 bytes count as 32 KiB,
	// and 2048 of these rows as the whole budget.
	const columns, atLimit = 1023, 2048
	same := func(int) string { return strings.Repeat("x", 27) }
	lastLonger := func(key int) string { return strings.Repeat("x", 27+max(0, 1-key)) }
	byKey := []csvOrder{{Column: "key"}}
	page := func(end int) queryFluxArtifactCSVInput {
		return queryFluxArtifactCSVInput{OrderBy: byKey, Limit: new(500.0), Offset: new(float64(end - 500))}
	}
	fewer := page(atLimit + 1)
	fewer.Columns = []string{"key", "text"}
	groups := page(4096)
	groups.GroupBy = []string{"key", "text"}
	groups.Aggregates = []csvAggregate{{Op: "min", Column: "text"}, {Op: "max", Column: "text"}}

	for name, tc := range map[string]struct {
		text  string
		input queryFluxArtifactCSVInput
		total int
		err   string
	}{
		"sorted at the limit":   {table(atLimit, columns, same), page(atLimit + 1), atLimit, ""},
		"sorted over the limit": {table(atLimit+1, columns, same), page(atLimit + 1), 0, limitErr},
		"fewer columns":         {table(atLimit+1, columns, same), fewer, atLimit + 1, ""},
		// Every row after the first 2048 replaces another one.
		"replaced at the limit":    {table(3*atLimit, columns, same), page(atLimit), 3 * atLimit, ""},
		"replaced by a longer one": {table(3*atLimit, columns, lastLonger), page(atLimit), 0, limitErr},
		// The same page fails when it is sorted.
		"line order":        {table(500, 4194, same), queryFluxArtifactCSVInput{Limit: new(500.0)}, 500, ""},
		"line order sorted": {table(500, 4194, same), page(500), 0, limitErr},
		// The text is in three columns of the answer, which add up to 66 MiB.
		"groups": {table(4096, 2, func(int) string { return strings.Repeat("x", 5632) }), groups, 4096, ""},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			tc.input.Paths = []string{"a.csv"}
			q, err := tc.input.query()
			g.Expect(err).NotTo(HaveOccurred())
			var result csvQueryResult
			err = q.run(t.Context(), map[string]archiveFile{"a.csv": {text: tc.text}}, tc.input.Paths, &result)
			if tc.err != "" {
				g.Expect(err).To(MatchError(tc.err))
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(result.RowsTotal).To(Equal(tc.total))
		})
	}
}

func TestQueryArtifactCSVLargeRowsInLineOrder(t *testing.T) {
	g := NewWithT(t)
	// With the header line, 7 rows fit one answer.
	const fit = 7
	rows := make([][]string, 0, 60)
	for i := range cap(rows) {
		rows = append(rows, []string{fmt.Sprintf("%05d", i), strings.Repeat("x", 4096)})
	}
	header := []string{"key", "text"}
	f := newCSVFixture(t, map[string]string{
		"a.csv":     testCSV(t, header, rows...),
		"large.csv": testCSV(t, header, append([][]string{{"0", strings.Repeat("x", artifactContentLimit+1)}}, rows...)...),
	})
	input := queryFluxArtifactCSVInput{Paths: []string{"a.csv"}, Limit: new(500.0)}
	for _, offset := range []int{0, 10} {
		input.Offset = new(float64(offset))
		page := f.queryRows(t, input)
		g.Expect(page.records).To(Equal(rows[offset : offset+fit]))
		g.Expect([]int{page.RowsScanned, page.RowsMatched, page.RowsTotal}).To(Equal([]int{60, 60, 60}))
		g.Expect(page.Truncated).To(BeTrue())
		g.Expect(page.NextOffset).To(Equal(offset + fit))
	}
	input.Offset = nil
	records, _ := f.pages(t, input)
	g.Expect(records).To(Equal(rows))
	input.Paths = []string{"large.csv"}
	g.Expect(f.query(t, input, true)).To(Equal("GitRepository/flux/src: large.csv: record on line 2 does not fit in one answer; return fewer columns"))

	// kept returns the number of rows that a page holds after all the rows are offered.
	kept := func(offset int, rows [][]string) int {
		page := (&csvQuery{limit: 500, offset: offset}).newPage()
		for _, cells := range rows {
			g.Expect(page.offer(&csvRow{cells: cells})).To(Succeed())
		}
		g.Expect(page.offered).To(Equal(len(rows)))
		return len(page.finish())
	}
	g.Expect(kept(0, rows)).To(Equal(fit + 1))
	g.Expect(kept(10, rows)).To(Equal(fit + 1))
	// The separators of empty cells fill an answer too.
	g.Expect(kept(0, slices.Repeat([][]string{make([]string, 4096)}, 60))).To(Equal(9))
}

func TestQueryArtifactCSVOversizedRow(t *testing.T) {
	g := NewWithT(t)
	text := "key,text\n1,a\n2," + strings.Repeat("x", 4<<20) + "\n3,c\n"
	f := newCSVFixture(t, map[string]string{"a.csv": text})
	input := queryFluxArtifactCSVInput{Paths: []string{"a.csv"}}
	page := f.queryRows(t, input)
	g.Expect(page.records).To(Equal([][]string{{"1", "a"}}))
	g.Expect([]int{page.RowsScanned, page.RowsMatched, page.RowsTotal, page.NextOffset}).To(Equal([]int{3, 3, 3, 1}))
	g.Expect(page.Truncated).To(BeTrue())
	input.Offset = new(1.0)
	g.Expect(f.query(t, input, true)).To(Equal("GitRepository/flux/src: a.csv: record on line 3 does not fit in one answer; return fewer columns"))

	// The page holds the position of the row without its cells.
	q := boundCSVQuery(t, queryFluxArtifactCSVInput{}, map[string]archiveFile{"a.csv": {text: text}}, "a.csv")
	rows, err := q.collectRows(t.Context(), nil, &csvQueryResult{})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(rows).To(HaveLen(2))
	g.Expect(rows[1]).To(Equal(csvRow{file: "a.csv", line: 3, number: 2, oversized: true}))
}

// boundCSVQuery returns the query of the named files, ready to collect rows.
func boundCSVQuery(t *testing.T, input queryFluxArtifactCSVInput, files map[string]archiveFile, names ...string) *csvQuery {
	t.Helper()
	g := NewWithT(t)
	input.Paths = names
	q, err := input.query()
	g.Expect(err).NotTo(HaveOccurred())
	q.files, q.names = files, names
	header, err := q.readHeaders(t.Context())
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(q.bind(header)).To(Succeed())
	return q
}

func TestQueryArtifactCSVSharedGroupCells(t *testing.T) {
	g := NewWithT(t)
	// A page holds a group as it is, and a copy of a record.
	cells := []string{"text"}
	for _, orderBy := range [][]csvSort{nil, {{index: 0}}} {
		page := (&csvQuery{limit: 1, sorts: orderBy, input: queryFluxArtifactCSVInput{GroupBy: []string{"text"}}}).newPage()
		g.Expect(page.offer(&csvRow{cells: cells})).To(Succeed())
		g.Expect(unsafe.StringData(page.finish()[0].cells[0])).To(BeIdenticalTo(unsafe.StringData(cells[0])))
		page = (&csvQuery{limit: 1, sorts: orderBy}).newPage()
		g.Expect(page.offer(&csvRow{cells: cells})).To(Succeed())
		g.Expect(unsafe.StringData(page.finish()[0].cells[0])).NotTo(BeIdenticalTo(unsafe.StringData(cells[0])))
	}

	// The path of a file is the same string in all its groups and aggregates.
	files := map[string]archiveFile{"a.csv": {text: "n\n1\n2\n1\n"}, "b.csv": {text: "n\n1\n"}}
	q := boundCSVQuery(t, queryFluxArtifactCSVInput{
		GroupBy:    []string{"_file", "n"},
		Aggregates: []csvAggregate{{Op: "min", Column: "_file"}, {Op: "max", Column: "_file"}, {Op: "count_distinct", Column: "_file"}},
	}, files, "a.csv", "b.csv")
	rows, err := q.collectGroups(t.Context(), nil, &csvQueryResult{})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(rows).To(HaveLen(3))
	for i, want := range [][]string{
		{"a.csv", "1", "2", "a.csv", "a.csv", "1"},
		{"a.csv", "2", "1", "a.csv", "a.csv", "1"},
		{"b.csv", "1", "1", "b.csv", "b.csv", "1"},
	} {
		g.Expect(rows[i].cells).To(Equal(want))
		name := unsafe.StringData(q.names[slices.Index(q.names, want[0])])
		for _, column := range []int{0, 3, 4} {
			g.Expect(unsafe.StringData(rows[i].cells[column])).To(BeIdenticalTo(name))
		}
	}
}

func TestQueryArtifactCSVGroupsOfManyFiles(t *testing.T) {
	// Each file has two rows with a value that all the files have, and one row
	// with a value of its own. The index of a file takes two bytes from 128.
	const total = 140
	files := make(map[string]string, total)
	for i := range total {
		files[fmt.Sprintf("%03d.csv", i)] = fmt.Sprintf("n\nsame\n%d\nsame\n", i)
	}
	f := newCSVFixture(t, files)
	for name, tc := range map[string]struct {
		groupBy []string
		want    [][]string
	}{
		"file first": {[]string{"_file", "n"}, [][]string{
			{"127.csv", "127", "1"}, {"127.csv", "same", "2"},
			{"128.csv", "128", "1"}, {"128.csv", "same", "2"},
			{"129.csv", "129", "1"}, {"129.csv", "same", "2"},
		}},
		"file last": {[]string{"n", "_file"}, [][]string{
			{"127", "127.csv", "1"}, {"128", "128.csv", "1"}, {"129", "129.csv", "1"},
			{"same", "127.csv", "2"}, {"same", "128.csv", "2"}, {"same", "129.csv", "2"},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			input := queryFluxArtifactCSVInput{Paths: []string{"*.csv"}, GroupBy: tc.groupBy}
			parsed := f.queryRows(t, input)
			g.Expect(parsed.FilesQueried).To(Equal(total))
			g.Expect(parsed.RowsTotal).To(Equal(2 * total))
			// The condition drops rows, not files, so the indexes stay the same.
			input.Where = []csvCondition{{Column: "_file", Op: "=", Values: []string{"127.csv", "128.csv", "129.csv"}}}
			parsed = f.queryRows(t, input)
			g.Expect(parsed.FilesQueried).To(Equal(total))
			g.Expect(parsed.records).To(Equal(tc.want))
		})
	}
}

func TestQueryArtifactCSVCellsLimit(t *testing.T) {
	// header returns a header line of n columns.
	header := func(n int) string {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, "c%d,", i)
		}
		return strings.TrimSuffix(b.String(), ",") + "\n"
	}
	separators := strings.Repeat(",", csvCellsLimit)
	f := newCSVFixture(t, map[string]string{
		"limit.csv":  header(100000) + separators[1:] + "\n",
		"row.csv":    header(100000) + separators + "\n",
		"header.csv": header(100001),
		"quoted.csv": "c0,b\n1,\"" + separators + "\n" + separators + "\"\n",
		// The record starts after a blank line and a cell on two lines, and each
		// of its lines closes a quoted cell and opens another one.
		"lines.csv": "c0,b\n\n\"x\ny\",1\n1,\"\n" + strings.Repeat("\",,,,\"\n", 25000) + "\"\n",
		"last.csv":  "c0,b\n1" + separators,
	})
	for name, want := range map[string]string{
		"limit.csv":  "",
		"row.csv":    "record on line 2 has more than 100000 cells",
		"header.csv": "record on line 1 has more than 100000 cells",
		"quoted.csv": "",
		"lines.csv":  "record on line 5 has more than 100000 cells",
		"last.csv":   "record on line 2 has more than 100000 cells",
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			input := queryFluxArtifactCSVInput{Paths: []string{name}, Columns: []string{"c0"}}
			if want == "" {
				g.Expect(f.queryRows(t, input).RowsTotal).To(Equal(1))
				return
			}
			g.Expect(f.query(t, input, true)).To(Equal("GitRepository/flux/src: " + name + ": " + want))
		})
	}
}

func TestQueryArtifactCSVColumnLists(t *testing.T) {
	g := NewWithT(t)
	columns := make([]string, 0, 2000)
	for i := range cap(columns) {
		columns = append(columns, fmt.Sprintf("column%04d", i))
	}
	f := newCSVFixture(t, map[string]string{"short.csv": "a,b\n", "wide.csv": strings.Join(columns, ",") + "\n"})
	input := queryFluxArtifactCSVInput{Paths: []string{"short.csv"}, Columns: []string{"x"}}
	g.Expect(f.query(t, input, true)).To(Equal("GitRepository/flux/src: columns: unknown column x; columns: a, b, _file"))

	// Each name takes 12 bytes with its separator, so 341 of them fit 4096 bytes.
	list := strings.Join(columns[:341], ", ")
	input.Paths = []string{"wide.csv"}
	text := f.query(t, input, true)
	g.Expect(text).To(Equal("GitRepository/flux/src: columns: unknown column x; columns: " + list + " and 1660 more"))
	g.Expect(len(text)).To(BeNumerically("<", 4300))
	input.Columns, input.OrderBy = nil, []csvOrder{{Column: "x"}}
	g.Expect(f.query(t, input, true)).To(Equal("GitRepository/flux/src: order_by[0]: unknown column x; columns of the answer: " + list + " and 1659 more"))

	// The first name is listed at any length.
	long := strings.Repeat("x", csvColumnListLimit+1)
	g.Expect(csvColumnList([]string{long, "b", "c"})).To(Equal(long + " and 2 more"))
}

func TestQueryArtifactCSVPathNotText(t *testing.T) {
	g := NewWithT(t)
	f := newCSVFixture(t, map[string]string{"a.csv": "n\n1\n", "q\x01.csv": "n\n2\n"})
	paths := []string{"*.csv"}
	for _, input := range []queryFluxArtifactCSVInput{
		{Where: []csvCondition{{Column: "_file", Op: "=", Value: new("a.csv")}}},
		{Columns: []string{"n", "_file"}},
		{GroupBy: []string{"_file"}},
		{Aggregates: []csvAggregate{{Op: "count_distinct", Column: "_file"}}},
	} {
		input.Paths = paths
		g.Expect(f.query(t, input, true)).To(Equal(`GitRepository/flux/src: "q\x01.csv": path is not text, _file cannot be used`))
	}
	g.Expect(f.queryRows(t, queryFluxArtifactCSVInput{Paths: paths}).records).To(Equal([][]string{{"1"}, {"2"}}))
	// Only the selected files count.
	g.Expect(f.queryRows(t, queryFluxArtifactCSVInput{Paths: []string{"a.csv"}, Columns: []string{"_file"}}).records).To(Equal([][]string{{"a.csv"}}))
}

// countingContext counts the checks of the context and is never cancelled.
type countingContext struct {
	context.Context
	checks int
}

// Err counts the check.
func (c *countingContext) Err() error {
	c.checks++
	return nil
}

func TestQueryArtifactCSVCancelled(t *testing.T) {
	var text strings.Builder
	text.WriteString("n\n")
	for i := range 3 * artifactScanLines {
		text.WriteString(strconv.Itoa(i) + "\n")
	}
	files := map[string]archiveFile{"a.csv": {text: text.String()}, "b.csv": {text: "n\n1\n"}}
	for name, tc := range map[string]struct {
		input queryFluxArtifactCSVInput
		// passes is how often the rows are read.
		passes int
	}{
		"rows":   {queryFluxArtifactCSVInput{}, 1},
		"sorted": {queryFluxArtifactCSVInput{OrderBy: []csvOrder{{Column: "n"}}}, 2},
		"groups": {queryFluxArtifactCSVInput{GroupBy: []string{"n"}, Aggregates: []csvAggregate{{Op: "max", Column: "n"}}}, 2},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			tc.input.Paths = []string{"*.csv"}
			run := func(ctx context.Context) error {
				q, err := tc.input.query()
				g.Expect(err).NotTo(HaveOccurred())
				return q.run(ctx, files, []string{"a.csv", "b.csv"}, &csvQueryResult{})
			}
			counting := &countingContext{Context: t.Context()}
			g.Expect(run(counting)).To(Succeed())
			g.Expect(counting.checks).To(BeNumerically(">=", 2+5*tc.passes))
			for checks := range counting.checks {
				g.Expect(run(&expiringContext{t.Context(), checks})).To(MatchError(context.Canceled))
			}
		})
	}
}

func TestQueryArtifactCSVDownloadPermission(t *testing.T) {
	g := NewWithT(t)
	f := newReportFixture(t)
	input := queryFluxArtifactCSVInput{Kind: "Kustomization", Namespace: "apps", Name: "app", Paths: []string{"index.csv"}}
	for _, allowed := range []bool{false, true} {
		f.allowDownload.Store(allowed)
		f.review.Store(nil)
		result, _, err := f.manager.HandleQueryFluxArtifactCSV(f.ctx, nil, input)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(result.IsError).To(Equal(!allowed))
		g.Expect(f.review.Load()).To(Equal(&authzv1.ResourceAttributes{
			Verb: "download", Group: "source.toolkit.fluxcd.io", Resource: "externalartifacts", Namespace: "flux", Name: "src",
		}))
		if allowed {
			g.Expect(f.requests.Load()).To(Equal(int32(1)))
			continue
		}
		g.Expect(result.Content[0].(*mcp.TextContent).Text).To(Equal("ExternalArtifact/flux/src: download is not allowed by RBAC"))
		g.Expect(f.requests.Load()).To(BeZero())
	}
}

func TestQueryArtifactCSVScope(t *testing.T) {
	g := NewWithT(t)
	f := newReportFixture(t)
	input := queryFluxArtifactCSVInput{Paths: []string{"index.csv"}}
	ctx := f.ctx
	f.ctx = WithScopes(ctx, []string{ScopesPrefix + ToolReadFluxArtifactFiles})
	g.Expect(f.query(t, input, true)).To(Equal("at least one of the following scopes is required: {toolbox:query_flux_artifact_csv, toolbox:read_only}"))
	g.Expect(f.requests.Load()).To(BeZero())
	for _, scope := range []string{ScopesPrefix + ToolQueryFluxArtifactCSV, ScopeReadOnly} {
		f.ctx = WithScopes(ctx, []string{scope})
		f.query(t, input, false)
	}
}

// TestQueryArtifactCSVSlot takes the slots that the other artifact tools use.
func TestQueryArtifactCSVSlot(t *testing.T) {
	g := NewWithT(t)
	f := newReportFixture(t)
	input := queryFluxArtifactCSVInput{Paths: []string{"index.csv"}}
	releases := make([]func(), 0, artifactConcurrency)
	for range artifactConcurrency {
		release, err := f.manager.acquireArtifactSlot(t.Context())
		g.Expect(err).NotTo(HaveOccurred())
		releases = append(releases, release)
	}
	ctx, cancel := context.WithCancel(f.ctx)
	cancel()
	allowed := f.ctx
	f.ctx = ctx
	g.Expect(f.query(t, input, true)).To(Equal("waiting for a free artifact slot: context canceled"))
	g.Expect(f.requests.Load()).To(BeZero())

	releases[0]()
	f.ctx = allowed
	f.query(t, input, false)
	g.Expect(f.manager.artifactSlots).To(HaveLen(artifactConcurrency - 1))
	releases[1]()
	g.Expect(f.manager.artifactSlots).To(BeEmpty())
}

func TestQueryArtifactCSVToolTexts(t *testing.T) {
	g := NewWithT(t)
	connect := func(inCluster bool) *mcp.ClientSession {
		server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "test"}, nil)
		NewManager(nil, time.Second, false, true, false).RegisterTools(server, inCluster)
		st, ct := mcp.NewInMemoryTransports()
		_, err := server.Connect(t.Context(), st, nil)
		g.Expect(err).NotTo(HaveOccurred())
		session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "test"}, nil).Connect(t.Context(), ct, nil)
		g.Expect(err).NotTo(HaveOccurred())
		t.Cleanup(func() { _ = session.Close() })
		return session
	}
	find := func(session *mcp.ClientSession) *mcp.Tool {
		result, err := session.ListTools(t.Context(), &mcp.ListToolsParams{})
		g.Expect(err).NotTo(HaveOccurred())
		for _, tool := range result.Tools {
			if tool.Name == "query_flux_artifact_csv" {
				return tool
			}
		}
		return nil
	}
	g.Expect(find(connect(false))).To(BeNil())
	session := connect(true)
	tool := find(session)
	g.Expect(tool).NotTo(BeNil())
	g.Expect(tool.Annotations).To(Equal(&mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true}))
	g.Expect(tool.Description).To(Equal("Filters, groups, counts and sorts the rows of CSV files in the artifact of a Flux source, or of the source a Kustomization or HelmRelease consumes. Returns the rows as CSV with a header line, with rowsMatched (rows that meet where) and rowsTotal (rows or groups before limit and offset). Output is capped at ~32 KiB per call: a truncated answer reports nextOffset (repeat the call with offset set to it, at the same artifact revision)."))

	expectSchema := func(schema any, required []any, descriptions map[string]string) map[string]any {
		object := schema.(map[string]any)
		g.Expect(object["required"]).To(ConsistOf(required...))
		properties := object["properties"].(map[string]any)
		g.Expect(properties).To(HaveLen(len(descriptions)))
		for name, description := range descriptions {
			g.Expect(properties[name]).To(HaveKeyWithValue("description", description), name)
		}
		return properties
	}
	properties := expectSchema(tool.InputSchema, []any{"kind", "name", "namespace", "paths"}, map[string]string{
		"kind":       "Kind of the Flux resource: GitRepository, OCIRepository, Bucket, HelmChart, ExternalArtifact, Kustomization or HelmRelease.",
		"name":       "Name of the resource.",
		"namespace":  "Namespace of the resource.",
		"paths":      "CSV file paths or doublestar globs relative to the artifact root, up to 100. All selected files must have the same header line.",
		"where":      "Conditions that a row must meet, all of them, up to 20.",
		"columns":    "Columns to return, in this order. Defaults to all the columns of the header; add _file for the file of each row. Not with group_by or aggregates.",
		"group_by":   "Columns that define a group, up to 10; _file groups by file. Returns one row per group, with a count column.",
		"aggregates": "More columns per group, up to 10, each named <op>_<column>. Without group_by, all the rows that meet where are one group.",
		"order_by":   "Columns of the answer to sort by, up to 5; for groups these include count and the aggregates. Defaults to file and line order, or to the group_by values.",
		"limit":      "Max rows to return (1-500). Defaults to 50.",
		"offset":     "Rows to skip (0-10000). Defaults to 0.",
	})
	items := func(name string) any { return properties[name].(map[string]any)["items"] }
	where := expectSchema(items("where"), []any{"column", "op"}, map[string]string{
		"column": "Column of the header line, or _file for the file of the row.",
		"op":     "One of =, !=, <, <=, >, >=, matches, not matches. = and != compare as text. <, <=, >, >= compare as numbers when value is a number, and then match only numeric cells; otherwise as text. They never match an empty cell. matches and not matches take a case-insensitive RE2 expression.",
		"value":  "Value to compare with; can be empty. Set value or values, not both.",
		"values": "Values for = (any of them) or != (none of them), up to 1000.",
	})
	g.Expect(where["op"]).To(HaveKeyWithValue("enum", []any{"=", "!=", "<", "<=", ">", ">=", "matches", "not matches"}))
	aggregates := expectSchema(items("aggregates"), []any{"op", "column"}, map[string]string{
		"op":     "One of count_distinct, sum, min, max. sum adds the cells that are numbers; min and max skip empty cells; count_distinct counts empty as a value.",
		"column": "Column to aggregate.",
	})
	g.Expect(aggregates["op"]).To(HaveKeyWithValue("enum", []any{"count_distinct", "sum", "min", "max"}))
	expectSchema(items("order_by"), []any{"column"}, map[string]string{
		"column": "Column of the answer to sort by.",
		"desc":   "Sort from high to low. Defaults to false. Empty cells sort last either way.",
	})

	// An op out of the enum is refused before the handler runs.
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: tool.Name, Arguments: map[string]any{
		"kind": "Bucket", "namespace": "flux", "name": "src", "paths": []string{"a.csv"},
		"where": []any{map[string]any{"column": "a", "op": "like", "value": "x"}},
	}})
	if err == nil {
		g.Expect(result.IsError).To(BeTrue())
		err = fmt.Errorf("%s", result.Content[0].(*mcp.TextContent).Text)
	}
	g.Expect(err).To(MatchError(ContainSubstring("enum")))

	// The instructions name the tool only when it is registered.
	const sentence = " For CSV files, call query_flux_artifact_csv to count, group or rank the rows instead of reading the lines.\n"
	m := NewManager(nil, time.Second, false, true, false)
	g.Expect(m.Instructions(true)).To(ContainSubstring("HelmRelease values and rendering." + sentence))
	g.Expect(m.Instructions(false)).NotTo(ContainSubstring("CSV"))
}
