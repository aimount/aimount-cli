package cli

import (
	"fmt"
	"math/big"
	"slices"
	"strings"
)

type instructionLine struct {
	mark byte
	text string
}

// Hirschberg splits at a longest common subsequence without allocating a
// lines-by-lines table, even when both 128 KiB instructions are mostly blank.
func instructionEdits(left, right []string, edits *[]instructionLine) {
	for len(left) > 0 && len(right) > 0 && left[0] == right[0] {
		*edits = append(*edits, instructionLine{' ', left[0]})
		left, right = left[1:], right[1:]
	}
	n, m := len(left), len(right)
	for n > 0 && m > 0 && left[n-1] == right[m-1] {
		n--
		m--
	}
	if n > 1 && m > 0 {
		mid := n / 2
		start := commonLengths(left[:mid], right[:m], false)
		end := commonLengths(left[mid:n], right[:m], true)
		split := 0
		for i := 1; i <= m; i++ {
			if start[i]+end[m-i] > start[split]+end[m-split] {
				split = i
			}
		}
		instructionEdits(left[:mid], right[:split], edits)
		instructionEdits(left[mid:n], right[split:m], edits)
	} else {
		match := -1
		if n == 1 {
			match = slices.Index(right[:m], left[0])
		}
		if match < 0 {
			for _, line := range left[:n] {
				*edits = append(*edits, instructionLine{'-', line})
			}
		}
		for i, line := range right[:m] {
			mark := byte('+')
			if i == match {
				mark = ' '
			}
			*edits = append(*edits, instructionLine{mark, line})
		}
	}
	for _, line := range left[n:] {
		*edits = append(*edits, instructionLine{' ', line})
	}
}

// The bit-parallel LCS recurrence marks where each prefix's length increases.
// A subtraction moves each set bit to the first matching position in its gap.
func commonLengths(left, right []string, reverse bool) []int {
	positions := map[string]*big.Int{}
	for i, line := range right {
		if positions[line] == nil {
			positions[line] = new(big.Int)
		}
		if reverse {
			i = len(right) - 1 - i
		}
		positions[line].SetBit(positions[line], i, 1)
	}
	var row, x, y big.Int
	for i := range left {
		if reverse {
			i = len(left) - 1 - i
		}
		if matches := positions[left[i]]; matches != nil {
			x.Or(&row, matches)
			y.Lsh(&row, 1).SetBit(&y, 0, 1)
			row.AndNot(&x, y.Sub(&x, &y))
		}
	}
	lengths := make([]int, len(right)+1)
	for i := range right {
		lengths[i+1] = lengths[i] + int(row.Bit(i))
	}
	return lengths
}

func instructionDiff(before, after string, verbose bool) string {
	var edits []instructionLine
	instructionEdits(slices.Collect(strings.Lines(before)), slices.Collect(strings.Lines(after)), &edits)
	var added, removed int
	for _, line := range edits {
		switch line.mark {
		case '+':
			added++
		case '-':
			removed++
		}
	}
	var out strings.Builder
	fmt.Fprintf(&out, "Instructions changed (+%d/-%d)", added, removed)
	if !verbose {
		return out.String()
	}
	out.WriteString("\n--- saved\n+++ desired")
	const context = 2
	old, next := 0, 0
	for i := 0; i < len(edits); {
		if edits[i].mark == ' ' {
			old++
			next++
			i++
			continue
		}
		start, end := max(0, i-context), i+1
		for j := end; j < len(edits) && j-end <= 2*context; j++ {
			if edits[j].mark != ' ' {
				end = j + 1
			}
		}
		end = min(len(edits), end+context)
		left, right := old-(i-start), next-(i-start)
		for ; i < end; i++ {
			if edits[i].mark != '+' {
				old++
			}
			if edits[i].mark != '-' {
				next++
			}
		}
		fmt.Fprintf(&out, "\n@@ -%d,%d +%d,%d @@", min(left+1, old), old-left, min(right+1, next), next-right)
		for _, line := range edits[start:end] {
			fmt.Fprintf(&out, "\n%c%s", line.mark, textValue(strings.TrimSuffix(line.text, "\n")))
			if !strings.HasSuffix(line.text, "\n") {
				out.WriteString("\n\\ No newline at end of file")
			}
		}
	}
	return out.String()
}
