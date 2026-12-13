package wbexecutor

import (
	"strings"
	"testing"
)

func TestDSMLResidualFilterMatchesCompleteStandaloneTags(t *testing.T) {
	for _, tag := range []string{
		"</｜DSML｜invoke>",
		"</｜｜DSML｜｜calls>",
		"</|DSML|invoke>",
		"</||DSML||calls>",
	} {
		t.Run(tag, func(t *testing.T) {
			var filter dsmlResidualFilter
			cut := strings.Index(tag, "DSML") + 2
			output := filter.push(tag[:cut], false) + filter.push(tag[cut:], false) + filter.push("", true)
			if output != "" || !filter.removed {
				t.Fatalf("output=%q removed=%v, want removed standalone tag", output, filter.removed)
			}
		})
	}
}

func TestDSMLResidualFilterPreservesReferencesAndBoundsPending(t *testing.T) {
	var filter dsmlResidualFilter
	quoted := "quoted: </｜DSML｜invoke>"
	if got := filter.push(quoted, false); got != quoted || filter.removed || filter.pending != "" {
		t.Fatalf("quoted content=%q removed=%v pending=%q", got, filter.removed, filter.pending)
	}
	prefix := "</" + strings.Repeat("x", maxDSMLCandidateBytes)
	if got := filter.push(prefix, false); got != prefix || filter.pending != "" {
		t.Fatalf("long non-candidate was buffered: output=%q pending=%q", got, filter.pending)
	}
}

func TestDSMLResidualFilterTracksLineAcrossDeltas(t *testing.T) {
	const tag = "</｜｜DSML｜｜ invoke>"
	for _, tc := range []struct {
		parts []string
		want  string
	}{
		{[]string{"quoted: ", tag}, "quoted: " + tag},
		{[]string{"text ", tag + "\r\n", tag}, "text " + tag + "\r\n"},
		{[]string{"```xml\n", tag, "\n``", "`\n", tag}, "```xml\n" + tag + "\n```\n"},
		{[]string{"```\n", tag, "\n```", "\n", tag}, "```\n" + tag + "\n```\n"},
	} {
		var filter dsmlResidualFilter
		var got strings.Builder
		for _, part := range tc.parts {
			got.WriteString(filter.push(part, false))
		}
		got.WriteString(filter.push("", true))
		if got.String() != tc.want {
			t.Errorf("parts=%q got=%q want=%q", tc.parts, got.String(), tc.want)
		}
	}
	var filter dsmlResidualFilter
	if got := filter.push(tag+"x", false); got != tag+"x" {
		t.Errorf("mismatched line buffered: %q", got)
	}
}
