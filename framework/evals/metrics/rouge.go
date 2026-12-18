package metrics

import (
	"context"
	"errors"
	"strings"
)

// MaxLCSCells bounds the table ROUGE-Lsum builds for one pair of lines: 4M cells, 32 MB.
// A pair that needs more is refused with ErrTextTooLong instead of being allocated.
const MaxLCSCells = 4 << 20

// MaxLCSWork bounds the cells ROUGE-Lsum fills over all its pairs of lines together:
// 64M cells. Texts whose pairs add up to more are refused with ErrTextTooLong before
// any table is built. One pair within MaxLCSCells always fits.
const MaxLCSWork = 16 * MaxLCSCells

// ErrTextTooLong is returned for texts whose ROUGE-Lsum tables would exceed MaxLCSCells
// for one pair of lines or MaxLCSWork for all of them.
var ErrTextTooLong = errors.New("the texts are too long to score with ROUGE-Lsum: split them into shorter lines")

// RougeScores holds the F-measure of each ROUGE variant Maxim reports.
type RougeScores struct {
	Rouge1    float64
	Rouge2    float64
	RougeL    float64
	RougeLsum float64
}

// Rouge scores a candidate against a reference with rouge-score's algorithm, stemming
// on. ROUGE-1 and ROUGE-2 are n-gram overlap, ROUGE-L is the longest common
// subsequence, and ROUGE-Lsum is the union LCS over newline-separated sentences. An
// evaluator that needs one variant calls that variant's function, so it does not pay
// for the others. It returns ctx's error when ctx ends before the scores are computed.
func Rouge(ctx context.Context, candidate, reference string) (RougeScores, error) {
	lsum, err := RougeLsum(ctx, candidate, reference)
	if err != nil {
		return RougeScores{}, err
	}
	rougeL, err := RougeL(ctx, candidate, reference)
	if err != nil {
		return RougeScores{}, err
	}
	return RougeScores{
		Rouge1:    RougeN(candidate, reference, 1),
		Rouge2:    RougeN(candidate, reference, 2),
		RougeL:    rougeL,
		RougeLsum: lsum,
	}, nil
}

// RougeN is the ROUGE-N F-measure: n-gram overlap of the given order.
func RougeN(candidate, reference string, order int) float64 {
	return rougeN(TokenizeRouge(candidate), TokenizeRouge(reference), order)
}

// RougeL is the ROUGE-L F-measure: the longest common subsequence of the two texts.
// It needs memory linear in the reference, and returns ctx's error when ctx ends first.
func RougeL(ctx context.Context, candidate, reference string) (float64, error) {
	return rougeLCS(ctx, TokenizeRouge(candidate), TokenizeRouge(reference))
}

// RougeLsum is the ROUGE-Lsum F-measure: the union LCS over newline-separated
// sentences. It returns ErrTextTooLong when a pair of lines needs more than MaxLCSCells
// or all pairs together more than MaxLCSWork, and ctx's error when ctx ends first.
// Maxim passes the output as rouge-score's "target" and the expected output as its
// "prediction"; unlike ROUGE-N and ROUGE-L this F-measure is not symmetric, so the same
// order is kept and multi-line texts score as they do in Maxim.
func RougeLsum(ctx context.Context, candidate, reference string) (float64, error) {
	return rougeSummaryLCS(ctx, rougeSentences(candidate), rougeSentences(reference))
}

func rougeN(target, prediction []string, order int) float64 {
	targetCounts, predictionCounts := ngramCounts(target, order), ngramCounts(prediction, order)
	shared, targetTotal, predictionTotal := 0, 0, 0
	for ngram, count := range targetCounts {
		targetTotal += count
		shared += min(count, predictionCounts[ngram])
	}
	for _, count := range predictionCounts {
		predictionTotal += count
	}
	precision := float64(shared) / float64(max(predictionTotal, 1))
	recall := float64(shared) / float64(max(targetTotal, 1))
	return fmeasure(precision, recall)
}

func rougeLCS(ctx context.Context, target, prediction []string) (float64, error) {
	if len(target) == 0 || len(prediction) == 0 {
		return 0, nil
	}
	length, err := lcsLength(ctx, target, prediction)
	if err != nil {
		return 0, err
	}
	return fmeasure(float64(length)/float64(len(prediction)), float64(length)/float64(len(target))), nil
}

// lcsLength is the length of the longest common subsequence, computed in two rows. It
// checks ctx once per row.
func lcsLength(ctx context.Context, ref, can []string) (int, error) {
	previous := make([]int, len(can)+1)
	current := make([]int, len(can)+1)
	for i := 1; i <= len(ref); i++ {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		for j := 1; j <= len(can); j++ {
			if ref[i-1] == can[j-1] {
				current[j] = previous[j-1] + 1
			} else {
				current[j] = max(previous[j], current[j-1])
			}
		}
		previous, current = current, previous
	}
	return previous[len(can)], nil
}

// lcsTable is the dynamic-programming table of longest common subsequence lengths. It
// checks ctx once per row.
func lcsTable(ctx context.Context, ref, can []string) ([][]int, error) {
	table := make([][]int, len(ref)+1)
	cells := make([]int, (len(ref)+1)*(len(can)+1))
	for i := range table {
		table[i] = cells[i*(len(can)+1) : (i+1)*(len(can)+1)]
	}
	for i := 1; i <= len(ref); i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for j := 1; j <= len(can); j++ {
			if ref[i-1] == can[j-1] {
				table[i][j] = table[i-1][j-1] + 1
			} else {
				table[i][j] = max(table[i-1][j], table[i][j-1])
			}
		}
	}
	return table, nil
}

// lcsIndices returns the positions in ref of one longest common subsequence with can.
func lcsIndices(ctx context.Context, ref, can []string) ([]int, error) {
	table, err := lcsTable(ctx, ref, can)
	if err != nil {
		return nil, err
	}
	var indices []int
	for i, j := len(ref), len(can); i > 0 && j > 0; {
		switch {
		case ref[i-1] == can[j-1]:
			indices = append(indices, i-1)
			i--
			j--
		case table[i][j-1] > table[i-1][j]:
			j--
		default:
			i--
		}
	}
	return indices, nil
}

// rougeSentences splits text into its non-empty lines and tokenizes each.
func rougeSentences(text string) [][]string {
	var sentences [][]string
	for _, line := range strings.Split(text, "\n") {
		if line != "" {
			sentences = append(sentences, TokenizeRouge(line))
		}
	}
	return sentences
}

// rougeSummaryLCS is ROUGE-Lsum: for each reference sentence, the union of its LCS
// with every candidate sentence, with each token credited at most as often as it occurs.
func rougeSummaryLCS(ctx context.Context, refSentences, canSentences [][]string) (float64, error) {
	if len(refSentences) == 0 || len(canSentences) == 0 {
		return 0, nil
	}
	work := 0
	for _, ref := range refSentences {
		for _, can := range canSentences {
			cells := (len(ref) + 1) * (len(can) + 1)
			work += cells
			if cells > MaxLCSCells || work > MaxLCSWork {
				return 0, ErrTextTooLong
			}
		}
	}
	refCounts, canCounts := map[string]int{}, map[string]int{}
	refTotal, canTotal := 0, 0
	for _, sentence := range refSentences {
		refTotal += len(sentence)
		for _, token := range sentence {
			refCounts[token]++
		}
	}
	for _, sentence := range canSentences {
		canTotal += len(sentence)
		for _, token := range sentence {
			canCounts[token]++
		}
	}
	if refTotal == 0 || canTotal == 0 {
		return 0, nil
	}
	hits := 0
	for _, ref := range refSentences {
		union := make([]bool, len(ref))
		for _, can := range canSentences {
			indices, err := lcsIndices(ctx, ref, can)
			if err != nil {
				return 0, err
			}
			for _, index := range indices {
				union[index] = true
			}
		}
		for index, inUnion := range union {
			if !inUnion {
				continue
			}
			token := ref[index]
			if canCounts[token] > 0 && refCounts[token] > 0 {
				hits++
				canCounts[token]--
				refCounts[token]--
			}
		}
	}
	return fmeasure(float64(hits)/float64(canTotal), float64(hits)/float64(refTotal)), nil
}
