package web

import (
	"regexp"
	"slices"
	"strings"
	"testing"
)

// TestTableCellsFollowTheirHeadings: on phones the tables of Statistics and
// Models become cards, where each cell carries its label and CSS sets the order.
// On a desktop the cells must stand under their headings, so both are written in
// the same order. (The Sessions table once had them mixed up.)
func TestTableCellsFollowTheirHeadings(t *testing.T) {
	raw, err := webFS.ReadFile("web/app.js")
	if err != nil {
		t.Fatal(err)
	}
	heading := regexp.MustCompile(`sortHeader\('([^']+)'|<th(?: [^>]*)?>([^<]+)</th>`)
	cell := regexp.MustCompile(`data-label="([^"]+)"`)
	funcs := strings.Split(string(raw), "\n  function ")
	seen := map[string]bool{}
	for _, body := range funcs {
		name, _, _ := strings.Cut(body, "(")
		if !slices.Contains([]string{"statsProvidersHTML", "statsSessionsHTML", "statsModelsHTML", "statsUsersHTML", "openDesignPaneHtml"}, name) {
			continue
		}
		seen[name] = true
		var heads, cells []string
		for _, m := range heading.FindAllStringSubmatch(body, -1) {
			heads = append(heads, m[1]+m[2])
		}
		for _, m := range cell.FindAllStringSubmatch(body, -1) {
			cells = append(cells, m[1])
		}
		// The first column is the card's title and has no label; a last column
		// built by a helper ("Show in opencode") is not in this text.
		want := slices.DeleteFunc(slices.Clone(heads[min(1, len(heads)):]), func(h string) bool { return h == "Show in opencode" })
		if len(cells) < 4 || !slices.Equal(cells, want) {
			t.Errorf("%s: cells %q do not follow the headings %q", name, cells, want)
		}
	}
	if len(seen) != 5 {
		t.Errorf("found the tables %v, want 5: adjust this test to the new names", seen)
	}
}
