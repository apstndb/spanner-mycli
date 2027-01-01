// Copyright 2025 apstndb
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package format

import (
	"container/heap"
	"slices"

	"github.com/samber/lo"
)

// MarginalCostStrategy minimizes total wrap-lines across all cells using a
// greedy max-heap approach. At each step, it widens the column that saves the
// most wrap-lines per added character, by the fewest characters that save any.
//
// It evaluates each column at most once per candidate width, so the cost is
// O(numCols * availableWidth) wrap-line counts.
type MarginalCostStrategy struct{}

func (MarginalCostStrategy) CalculateWidths(wc *widthCalculator, availableWidth int,
	headers []string, rows []Row, hints []ColumnHint,
) []int {
	numCols := len(headers)

	// Collect all cell texts per column (header + rows).
	columnTexts := make([][]string, numCols)
	for i, h := range headers {
		columnTexts[i] = append(columnTexts[i], h)
	}
	for _, row := range rows {
		for i := range numCols {
			if i < len(row) {
				columnTexts[i] = append(columnTexts[i], row[i].RawText())
			}
		}
	}

	// Start with header-proportional allocation + preferred/min width floor.
	adjustedWidths := wc.adjustByHeader(headers, availableWidth)
	applyColumnFloors(adjustedWidths, hints, availableWidth)

	remaining := availableWidth - lo.Sum(adjustedWidths)
	if remaining <= 0 {
		return adjustedWidths
	}

	// Compute current and minimum total wrap-lines per column. Only texts that a
	// wider column can still improve affect the choice, so drop the others.
	currentWrapLines := make([]int, numCols)
	minWrapLines := make([]int, numCols)
	for i := range numCols {
		columnTexts[i] = slices.DeleteFunc(columnTexts[i], func(text string) bool {
			current := wrapLinesForWidth(wc, text, adjustedWidths[i])
			minimum := wrapLinesForWidth(wc, text, availableWidth)
			if current <= minimum {
				return true
			}
			currentWrapLines[i] += current
			minWrapLines[i] += minimum
			return false
		})
	}

	// nextGain finds the narrowest widening of a column that saves lines.
	// One more character often saves nothing: a 30-character value needs two
	// lines at every width from 15 to 29.
	nextGain := func(col int) (marginalEntry, bool) {
		if currentWrapLines[col] <= minWrapLines[col] {
			return marginalEntry{}, false
		}
		for step := 1; step <= remaining; step++ {
			benefit := currentWrapLines[col] - totalWrapLines(wc, columnTexts[col], adjustedWidths[col]+step)
			if benefit > 0 {
				return marginalEntry{col: col, step: step, benefit: benefit}, true
			}
		}
		return marginalEntry{}, false
	}

	// Build max-heap keyed on saved lines per added character.
	h := make(marginalHeap, 0, numCols)
	for i := range numCols {
		if entry, ok := nextGain(i); ok {
			h = append(h, entry)
		}
	}
	heap.Init(&h)

	// Greedily widen the column with the highest benefit per character.
	for h.Len() > 0 {
		top := heap.Pop(&h).(marginalEntry)
		if top.step > remaining {
			continue // Other columns may still have a gain that fits.
		}

		adjustedWidths[top.col] += top.step
		remaining -= top.step
		currentWrapLines[top.col] -= top.benefit

		if entry, ok := nextGain(top.col); ok {
			heap.Push(&h, entry)
		}
	}

	// Distribute any leftover to the column with most remaining wrap-lines.
	if remaining > 0 && numCols > 0 {
		maxIdx := 0
		maxWrap := currentWrapLines[0]
		for i := 1; i < numCols; i++ {
			if currentWrapLines[i] > maxWrap {
				maxWrap = currentWrapLines[i]
				maxIdx = i
			}
		}
		adjustedWidths[maxIdx] += remaining
	}

	return adjustedWidths
}

// totalWrapLines computes the sum of wrap-lines for all texts at the given width.
func totalWrapLines(wc *widthCalculator, texts []string, colWidth int) int {
	total := 0
	for _, t := range texts {
		total += wrapLinesForWidth(wc, t, colWidth)
	}
	return total
}

// marginalEntry holds the next widening of a column and the lines it saves.
type marginalEntry struct {
	col     int
	step    int
	benefit int
}

// marginalHeap implements heap.Interface for max-heap by benefit per character.
type marginalHeap []marginalEntry

func (h marginalHeap) Len() int { return len(h) }
func (h marginalHeap) Less(i, j int) bool {
	return h[i].benefit*h[j].step > h[j].benefit*h[i].step
}
func (h marginalHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *marginalHeap) Push(x any)   { *h = append(*h, x.(marginalEntry)) }
func (h *marginalHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}
