// Adapted to Go in December 2026 from LAME 4.1 takehiro.c (LGPL, see huffman.go and COPYING).

package lame

import "slices"

var pretab = [39]int{11: 1, 1, 1, 1, 2, 2, 3, 3, 3, 2}
var slen = [16][2]int{{0, 0}, {0, 1}, {0, 2}, {0, 3}, {3, 0}, {1, 1}, {1, 2}, {1, 3}, {2, 1}, {2, 2}, {2, 3}, {3, 1}, {3, 2}, {3, 3}, {4, 2}, {4, 3}}

type coding struct {
	huffman
	gain, scale, preflag, compress, scaleBits int
	sub                                       [3]int
	sf                                        [39]int
	ix                                        [576]int
}

// scalefactors returns their number and that of the first slen group.
func (k blockType) scalefactors() (n, split int) {
	if k == short {
		return 36, 18
	}
	return 21, 11
}

func (c *coding) preemphasis() bool {
	if c.preflag != 0 {
		return false
	}
	for i := 11; i < 21; i++ {
		if c.sf[i] != -2 && c.sf[i] < pretab[i] {
			return false
		}
	}
	for i := 11; i < 21; i++ {
		if c.sf[i] > 0 {
			c.sf[i] -= pretab[i]
		}
	}
	c.preflag = 1
	return true
}

// mpeg1_scale_bitcount. When reusing granule zero, keep the old
// compression index on a tie. -1 means reuse, -2 means don't care.
func (c *coding) scaleCost(reuse bool) bool {
	n, split := c.kind.scalefactors()
	if c.kind != short {
		c.preemphasis()
	}
	var top, count [2]int
	for i, v := range c.sf[:n] {
		if v == -1 {
			continue
		}
		j := i / split
		top[j] = max(top[j], v)
		count[j]++
	}
	if !reuse {
		c.scaleBits = tooMany
	}
	for k, p := range slen {
		if top[0] >= 1<<p[0] || top[1] >= 1<<p[1] {
			continue
		}
		bits := p[0]*count[0] + p[1]*count[1]
		if bits < c.scaleBits {
			c.scaleBits, c.compress = bits, k
		}
	}
	return c.scaleBits < tooMany
}

// best_scalefac_store and scfsi_calc. Zero bands can use any scale.
func (q *trial) store(ch int, reuse bool) {
	recalc := reuse
	used := 0
	for i := range q.n {
		if !slices.ContainsFunc(q.ix[q.edge[i]:q.edge[i+1]], func(v int) bool { return v != 0 }) {
			q.sf[i] = -2
			recalc = true
		} else {
			used |= q.sf[i]
		}
	}
	if q.scale == 0 && q.preflag == 0 && used != 0 && used&1 == 0 {
		for i := range q.n {
			if q.sf[i] > 0 {
				q.sf[i] /= 2
			}
		}
		q.scale = 1
		recalc = true
	}
	if q.kind != short && q.preemphasis() {
		recalc = true
	}
	if reuse {
		previous := &q.z.codes[0][ch]
		start := 0
		for j, end := range [...]int{6, 11, 16, 21} {
			if slices.EqualFunc(q.sf[start:end], previous.sf[start:end], func(v, old int) bool { return v < 0 || v == old }) {
				q.z.reuse[ch][j] = 1
				for i := start; i < end; i++ {
					q.sf[i] = -1
				}
			}
			start = end
		}
	}
	for i := range q.n {
		if q.sf[i] == -2 {
			q.sf[i] = 0
		}
	}
	if recalc {
		q.scaleCost(reuse)
	}
}
