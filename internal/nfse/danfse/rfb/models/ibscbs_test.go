package models

import (
	"encoding/xml"
	"testing"
)

// TestTribIBSCBSReadsBothLayouts: 1.02 puts CST and cClassTrib directly under
// trib; before it they came inside gIBSCBS.
func TestTribIBSCBSReadsBothLayouts(t *testing.T) {
	const fields = "<CST>200</CST><cClassTrib>200052</cClassTrib>"
	for name, doc := range map[string]string{
		"1.02":    "<IBSCBS><valores><trib>" + fields + "</trib></valores></IBSCBS>",
		"earlier": "<IBSCBS><valores><trib><gIBSCBS>" + fields + "</gIBSCBS></trib></valores></IBSCBS>",
	} {
		var g IBSCBSDPS
		if err := xml.Unmarshal([]byte(doc), &g); err != nil {
			t.Fatal(err)
		}
		if cst, class := g.Valores.Trib.Classification(); cst != "200" || class != "200052" {
			t.Errorf("%s: %q / %q", name, cst, class)
		}
	}
}
