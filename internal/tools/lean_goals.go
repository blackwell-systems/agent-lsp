package tools

import (
	"fmt"
	"strings"
	"unicode/utf16"

	"github.com/blackwell-systems/agent-lsp/internal/lsp"
	"github.com/blackwell-systems/agent-lsp/internal/types"
)

// leanGoalsHint explains which state inspect_symbol showed.
const leanGoalsHint = "These are the goals before the tactic when the position is at its start, and after it when the position is at the end of the line. Inspect both to see what a tactic does."

// formatLeanGoals renders the goals at a position for inspect_symbol, or
// returns "" when there is nothing to show. source is the file's text.
func formatLeanGoals(g lsp.LeanGoals, source string) string {
	switch {
	case g.InProof && len(g.Goals) == 0:
		// Lean also answers this after a sorry or a tactic that failed.
		return "**No goals left at this position.** That alone does not mean the theorem is proved: a `sorry` or a failed tactic also closes the goal. Check get_diagnostics for errors and `sorry` warnings."
	case g.InProof:
		title := "**1 goal to prove:**"
		if len(g.Goals) > 1 {
			title = fmt.Sprintf("**%d goals to prove** (tactics work on the first):", len(g.Goals))
		}
		return title + "\n" + leanBlocks(g.Goals)
	case g.Expected != "" && isLeanHole(textInRange(source, g.ExpectedRange)):
		return "**Expected here:**\n" + leanBlocks([]string{g.Expected})
	}
	return ""
}

func leanBlocks(goals []string) string {
	blocks := make([]string, len(goals))
	for i, g := range goals {
		blocks[i] = "```lean\n" + g + "\n```"
	}
	return strings.Join(blocks, "\n")
}

// isLeanHole reports whether a term stands for something still to be filled
// in. Lean gives an expected type for every term; on a finished one it only
// repeats the hover.
func isLeanHole(term string) bool {
	return term == "sorry" || term == "_" || strings.HasPrefix(term, "?")
}

// textInRange returns the text of a range within one line, or "".
func textInRange(source string, r types.Range) string {
	lines := strings.Split(source, "\n")
	if r.Start.Line != r.End.Line || r.Start.Line < 0 || r.Start.Line >= len(lines) {
		return ""
	}
	units := utf16.Encode([]rune(lines[r.Start.Line]))
	if r.Start.Character < 0 || r.End.Character > len(units) || r.Start.Character > r.End.Character {
		return ""
	}
	return string(utf16.Decode(units[r.Start.Character:r.End.Character]))
}
