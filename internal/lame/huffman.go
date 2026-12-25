/*
 *	MP3 huffman table selecting and bit counting
 *
 *	Copyright (c) 1999-2005 Takehiro TOMINAGA
 *	Copyright (c) 2002-2005 Gabriel Bouvigne
 *
 * This library is free software; you can redistribute it and/or
 * modify it under the terms of the GNU Library General Public
 * License as published by the Free Software Foundation; either
 * version 2 of the License, or (at your option) any later version.
 *
 * This library is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.	 See the GNU
 * Library General Public License for more details.
 *
 * You should have received a copy of the GNU Library General Public
 * License along with this library; if not, write to the
 * Free Software Foundation, Inc., 59 Temple Place - Suite 330,
 * Boston, MA 02111-1307, USA.
 */
// Adapted to Go in December 2026 from LAME 4.1 takehiro.c.

package lame

import "math/bits"

const tooMany = 100000

var longBands = [...]int{0, 4, 8, 12, 16, 20, 24, 30, 36, 42, 50, 60, 72, 88, 106, 128, 156, 190, 230, 276, 330, 384, 576}
var shortBands = [...]int{0, 4, 8, 12, 16, 22, 28, 38, 50, 64, 80, 100, 126, 192}
var linbits = [32]int{16: 1, 2, 3, 4, 6, 8, 10, 13, 4, 5, 6, 7, 8, 9, 11, 13}
var dimensions = [...]int{0, 2, 3, 3, 0, 4, 4, 6, 6, 6, 8, 8, 8, 16, 16, 16}

type huffman struct {
	kind                                blockType
	bits, big, end, quadBits, quadTable int
	r0, r1                              int
	tables                              [3]int
}

// Sum competing books in one pass. Each 16-bit field holds at most
// 288 pair lengths, so sums cannot carry into the next field.
type bookGroup struct {
	first, last, index int
	length             [256]uint64
}

// Indexed by peak value. All peaks above 15 share the escape books.
var pairBooks = func() (groups [17]*bookGroup) {
	groups[16] = escapes
	peak := 1
	for index, span := range [][2]int{{1, 1}, {2, 3}, {5, 6}, {7, 9}, {10, 12}, {13, 15}} {
		g := &bookGroup{first: span[0], last: span[1], index: index}
		for t := g.first; t <= g.last; t++ {
			for i, v := range books[t].length {
				g.length[i] |= uint64(v) << (16 * (t - g.first))
			}
		}
		for ; peak < dimensions[g.first]; peak++ {
			groups[peak] = g
		}
	}
	// Book 14 estimates book 16 with one escape bit.
	for i, v := range escapes.length {
		groups[15].length[i] |= uint64(uint16(v)+uint16(v>>32)) << 16
	}
	return
}()

// Escape books encode all magnitudes from 15 up as symbol 15.
// Keep the pair index a byte so the lookup covers its full range.
func escapeIndex(left, right int) byte {
	// Above 15 the negative difference sets all four symbol bits.
	l := left | (15-left)>>(bits.UintSize-1)
	r := right | (15-right)>>(bits.UintSize-1)
	return byte(l<<4 | r&15)
}

var escapes = func() *bookGroup {
	g := &bookGroup{first: 16, last: 31, index: 6}
	// The escape books share a 16x16 alphabet. Count symbols needing
	// extra bits in the third field, including values exactly equal to 15.
	for i, v := range books[16].length {
		esc := 0
		if i/16 == 15 {
			esc++
		}
		if i%16 == 15 {
			esc++
		}
		g.length[i] = uint64(v) | uint64(books[24].length[i])<<16 | uint64(esc)<<32
	}
	return g
}()

// Accumulate lengths for the predicted alphabet while finding the real
// peak. A byte index stays in bounds even for an incorrect guess.
// Only a matching alphabet can use the sum.
func (g *bookGroup) sum(x []int32) (int, uint64) {
	var sum uint64
	left, right := 0, 0
	if g.first == 16 {
		for i := 0; i < len(x)-1; i += 2 {
			l, r := int(x[i]), int(x[i+1])
			left, right = max(left, l), max(right, r)
			sum += g.length[escapeIndex(l, r)]
		}
	} else {
		n := dimensions[g.first]
		for i := 0; i < len(x)-1; i += 2 {
			l, r := int(x[i]), int(x[i+1])
			left, right = max(left, l), max(right, r)
			sum += g.length[byte(l*n+r)]
		}
	}
	return max(left, right), sum
}

// choose_table_x. Lengths include the sign bits. Book 14 stands
// for book 16, resolved when writing side information.
func choose(x []int32, previous int) (table, cost int) {
	// Most trials retain the previous alphabet. Both escape families
	// use the same lengths for all peaks above 15.
	guess := escapes
	if previous > 0 && previous < 16 {
		guess = pairBooks[dimensions[previous]-1]
	}
	peak, sum := guess.sum(x)
	if peak == 0 {
		return 0, 0
	}
	actual := pairBooks[min(peak, 16)]
	if actual != guess {
		_, sum = actual.sum(x)
	}
	return actual.choose(peak, sum)
}

// The largest excess over 15 determines the required number of linbits.
// For each width keep the first book that can represent it in each family.
var escapeBooks = func() (pairs [14][2]int) {
	a, b := 16, 24
	for width := range pairs {
		for linbits[a] < width {
			a++
		}
		for linbits[b] < width {
			b++
		}
		pairs[width] = [2]int{a, b}
	}
	return
}()

// Ties prefer the first book.
func (g *bookGroup) choose(peak int, sum uint64) (table, cost int) {
	if g == escapes {
		pair := escapeBooks[bits.Len(uint(peak-15))]
		a, b := pair[0], pair[1]
		esc := int(sum >> 32)
		u := int(uint16(sum)) + esc*linbits[a]
		v := int(uint16(sum>>16)) + esc*linbits[b]
		if v < u {
			return b, v
		}
		return a, u
	}
	table, cost = g.first, int(uint16(sum))
	for t := g.first + 1; t <= g.last; t++ {
		sum >>= 16
		if v := int(uint16(sum)); v < cost {
			table, cost = t, v
		}
	}
	return
}

var pairCosts = func() (costs [256][7]uint64) {
	for i := range costs {
		l, r := i/16, i%16
		for _, g := range pairBooks[1:16] {
			n := dimensions[g.first]
			if l < n && r < n {
				costs[i][g.index] = g.length[l*n+r]
			}
		}
		costs[i][6] = escapes.length[i]
	}
	return
}()

// For the final region search, accumulate every group's length up to
// each scalefactor boundary. Regions that can't use a book ignore its sum.
type regionCosts struct {
	peak   [22]int
	prefix [23][7]uint64
}

func (c *regionCosts) fill(x []int32, start int) int {
	i := start
	for ; longBands[i] < len(x); i++ {
		lo := longBands[i]
		end := min(longBands[i+1], len(x))
		var peak int
		sums := c.prefix[i]
		for j := lo; j < end; j += 2 {
			l, r := int(x[j]), int(x[j+1])
			peak = max(peak, l, r)
			p := &pairCosts[escapeIndex(l, r)]
			for k := range sums {
				sums[k] += p[k]
			}
		}
		c.prefix[i+1] = sums
		c.peak[i] = peak
	}
	return i
}

func (c *regionCosts) choose(lo, hi, peak int) (int, int) {
	if peak == 0 {
		return 0, 0
	}
	g := pairBooks[min(peak, 16)]
	return g.choose(peak, c.prefix[hi][g.index]-c.prefix[lo][g.index])
}

// huffman_init. Index the default split by big_values (number of pairs).
// The first four bands use (0, 0), even when a region is empty.
// All later splits fit within the preceding band boundary.
var regions = func() (splits [289][2]uint8) {
	subdivisions := [23][2]uint8{5: {0, 1}, {1, 1}, {1, 1}, {1, 2}, {2, 2}, {2, 3}, {2, 3}, {3, 4}, {3, 4}, {3, 4}, {4, 5}, {4, 5}, {4, 6}, {5, 6}, {5, 6}, {5, 7}, {6, 7}, {6, 7}}
	i := 1
	for pairs := range splits {
		big := pairs * 2
		for longBands[i] < big {
			i++
		}
		splits[pairs] = subdivisions[i]
	}
	return
}()

// At most 144 quads of up to 10 bits fit in each half.
var quadLengths = func() (length [16]uint32) {
	for i := range length {
		length[i] = uint32(books[32].length[i]) | uint32(books[33].length[i])<<16
	}
	return
}()

func (h *huffman) quads(x []int32) {
	h.end = len(x)
	var sum uint32
	for len(x) >= 4 {
		p := x[len(x)-4:]
		if p[0]|p[1]|p[2]|p[3] > 1 {
			break
		}
		j := p[0]<<3 | p[1]<<2 | p[2]<<1 | p[3]
		sum += quadLengths[j&15]
		x = x[:len(x)-4]
	}
	a, b := int(uint16(sum)), int(sum>>16)
	h.big = len(x)
	h.quadTable = 0
	if b < a {
		h.quadTable = 1
	}
	h.quadBits = min(a, b)
	h.bits = h.quadBits
}

// A fixed gain can leave entire regions untouched. The table numbers
// already live in huffman, so cache just the boundaries and bit counts.
type pairCache struct {
	edges [4]int
	cost  [3]int
}

// edges bounds the three regions of big_values.
func (h *huffman) edges() [4]int {
	a, b := 36, h.big
	if h.kind == normal {
		a = longBands[h.r0+1]
		b = min(b, longBands[h.r0+h.r1+2])
	}
	return [4]int{0, min(a, b), b, h.big}
}

// noquant_count_bits. Unused table fields retain the previous trial.
func (h *huffman) count(x []int32, prev *pairCache, lo, hi int) {
	i := len(x)
	for i > 1 && x[i-1]|x[i-2] == 0 {
		i -= 2
	}
	h.quads(x[:i])
	if h.big == 0 {
		prev.edges = [4]int{}
		return
	}
	if h.kind == normal {
		r := regions[h.big/2]
		h.r0, h.r1 = int(r[0]), int(r[1])
	}
	edges := h.edges()
	for i := range 3 {
		start, end := edges[i], edges[i+1]
		if start == end {
			continue
		}
		if lo < end && hi > start || start != prev.edges[i] || end != prev.edges[i+1] {
			h.tables[i], prev.cost[i] = choose(x[start:end], h.tables[i])
		}
		h.bits += prev.cost[i]
	}
	prev.edges = edges
}

// best_huffman_divide. Cache the cheapest first two regions for each
// possible start of region 2. Try a second alignment of the count1 groups.
func (h *huffman) optimize(x []int32) {
	type split struct{ bits, first, t0, t1 int }
	var prefix [23]split
	var costs regionCosts
	end := 0
	if h.kind == normal {
		for i := range prefix {
			prefix[i].bits = tooMany
		}
		end = costs.fill(x[:h.big], 0)
		peak := 0
		// The three regions cover bands [0, i), [i, j) and [j, end).
		for i := 1; i <= 16 && i < end; i++ {
			peak = max(peak, costs.peak[i-1])
			t, n := costs.choose(0, i, peak)
			middle := 0
			for j := i + 1; j <= i+8 && j < end; j++ {
				middle = max(middle, costs.peak[j-1])
				u, m := costs.choose(i, j, middle)
				if n+m < prefix[j].bits {
					prefix[j] = split{n + m, i, t, u}
				}
			}
		}
	}
	search := func(trial huffman) {
		var tail [23]int
		for i := end - 1; i >= 2; i-- {
			tail[i] = max(tail[i+1], costs.peak[i])
		}
		for j := 2; j < end; j++ {
			p := prefix[j]
			trial.bits = p.bits + trial.quadBits
			if trial.bits >= h.bits {
				break
			}
			t, n := costs.choose(j, end, tail[j])
			trial.bits += n
			if trial.bits < h.bits {
				// MPEG stores the first two band counts minus one.
				trial.r0, trial.r1 = p.first-1, j-p.first-1
				trial.tables = [3]int{p.t0, p.t1, t}
				*h = trial
			}
		}
	}
	if h.kind == normal {
		search(*h)
	}
	if h.big == 0 || x[h.big-2]|x[h.big-1] > 1 || h.end+2 > 576 {
		return
	}
	trial := *h
	// This moves one pair into count1. The pair before it, if any, holds a
	// value above 1, or the first scan would not have stopped there.
	trial.quads(x[:h.end+2])
	if h.kind == normal {
		// Moving a pair into count1 only changes the last band.
		end = costs.fill(x[:trial.big], end-1)
		search(trial)
		return
	}
	edges := trial.edges()
	for i := range 2 {
		if lo, hi := edges[i], edges[i+1]; lo < hi {
			t, n := choose(x[lo:hi], trial.tables[i])
			trial.tables[i] = t
			trial.bits += n
		}
	}
	if trial.bits < h.bits {
		*h = trial
	}
}
