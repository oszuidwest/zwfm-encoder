/*
 *      MP3 bitstream Output interface for LAME
 *
 *      Copyright (c) 1999-2000 Mark Taylor
 *      Copyright (c) 1999-2002 Takehiro Tominaga
 *
 * This library is free software; you can redistribute it and/or
 * modify it under the terms of the GNU Library General Public
 * License as published by the Free Software Foundation; either
 * version 2 of the License, or (at your option) any later version.
 *
 * This library is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the GNU
 * Library General Public License for more details.
 *
 * You should have received a copy of the GNU Library General Public
 * License along with this library; if not, write to the
 * Free Software Foundation, Inc., 59 Temple Place - Suite 330,
 * Boston, MA 02111-1307, USA.
 *
 * $Id$
 */
// Adapted to Go in December 2026 from LAME 4.1 bitstream.c for MPEG-1 stereo.

package lame

import (
	"encoding/binary"
	"errors"
)

type bitsOut struct {
	data []byte
	n    int
}

// putbits2. Appends up to 56 bits. Every write also clears the bits that
// follow, so the first byte and seven spare bytes at the end are the
// caller's concern.
func (b *bitsOut) put(v, width int) {
	p := b.data[b.n/8:]
	word := uint64(p[0])<<56 | uint64(v)<<(64-b.n%8-width)
	binary.BigEndian.PutUint64(p, word)
	b.n += width
}

func resolve(t int) int {
	if t == 14 {
		return 16
	}
	return t
}

// write_granule_side_info.
func (b *bitsOut) side(c *coding) {
	b.put(c.bits+c.scaleBits, 12)
	b.put(c.big/2, 9)
	b.put(c.gain, 8)
	b.put(c.compress, 4)
	if c.kind == normal {
		b.put(0, 1)
		for _, t := range c.tables {
			b.put(resolve(t), 5)
		}
		b.put(c.r0, 4)
		b.put(c.r1, 3)
	} else {
		b.put(1, 1)
		b.put(int(c.kind), 2)
		b.put(0, 1)
		for _, t := range c.tables[:2] {
			b.put(resolve(t), 5)
		}
		for _, v := range c.sub {
			b.put(v, 3)
		}
	}
	b.put(c.preflag, 1)
	b.put(c.scale, 1)
	b.put(c.quadTable, 1)
}

// Huffmancode. The book lengths already include the signs.
func (b *bitsOut) pairs(t int, x []int, spectrum []float32) {
	t = resolve(t)
	if t == 0 {
		return
	}
	extra := linbits[t]
	n := 16
	if t < 16 {
		n = dimensions[t]
	} else if t < 24 {
		t = 16
	} else {
		t = 24
	}
	book := &books[t]
	for i := 1; i < len(x) && i < len(spectrum); i += 2 {
		a, d := x[i-1], x[i]
		index := min(a, 15)*n + min(d, 15)
		word, width := int(book.code[index]), int(book.length[index])
		word, width = tail(word, width, a, extra, spectrum[i-1])
		word, width = tail(word, width, d, extra, spectrum[i])
		b.put(word, width)
	}
}

// tail appends the escape bits and the sign of one value to a code word.
func tail(word, width, v, extra int, line float32) (int, int) {
	if v >= 15 {
		word = word<<extra | (v - 15)
		width += extra
	}
	if v != 0 {
		word <<= 1
		if line < 0 {
			word++
		}
	}
	return word, width
}

// writeMainData and huffman_coder_count1.
func (b *bitsOut) main(c *coding, x *[576]float32) {
	n, split := c.kind.scalefactors()
	for i, v := range c.sf[:n] {
		if v >= 0 {
			b.put(v, slen[c.compress][i/split])
		}
	}
	edges := c.edges()
	for i, t := range c.tables {
		lo, hi := edges[i], edges[i+1]
		b.pairs(t, c.ix[lo:hi], x[lo:hi])
	}
	book := &books[32+c.quadTable]
	for i := c.big; i < c.end; i += 4 {
		index, signs := 0, 0
		for j := i; j < i+4; j++ {
			index = index*2 + c.ix[j]
			if c.ix[j] != 0 {
				signs *= 2
				if x[j] < 0 {
					signs++
				}
			}
		}
		b.put(int(book.code[index])+signs, int(book.length[index]))
	}
}

type stream struct {
	index, payload int
	// Up to 511 borrowed bytes can span four 156-byte payloads.
	headers       [5][36]byte
	pending, left int
	ancillary     int
	scratch       [1536]byte
}

// start returns an empty writer for main data.
func (s *stream) start() bitsOut {
	s.scratch[0] = 0
	return bitsOut{data: s.scratch[:]}
}

// drain_into_ancillary. These are stuffing bits, independent of tags.
func (s *stream) drain(b *bitsOut, n int) {
	for _, c := range "LAME" {
		if n < 8 {
			break
		}
		b.put(int(c), 8)
		n -= 8
	}
	if n >= 32 {
		for _, c := range Version {
			b.put(int(c), 8)
			n -= 8
		}
	}
	for ; n > 0; n-- {
		b.put(s.ancillary, 1)
		s.ancillary ^= 1
	}
}

// putheader_bits. Reservoir borrowing moves main data across frame
// boundaries. Insert pending headers only when reaching the next payload.
func (s *stream) emit(dst, data []byte) []byte {
	for len(data) > 0 {
		if s.left == 0 {
			dst = append(dst, s.headers[0][:]...)
			s.pending--
			copy(s.headers[:s.pending], s.headers[1:s.pending+1])
			s.left = s.payload
		}
		n := min(len(data), s.left)
		dst = append(dst, data[:n]...)
		data = data[n:]
		s.left -= n
	}
	return dst
}

// format_bitstream and encodeSideInfo2.
func (s *stream) write(dst []byte, z *quantizer, gr *[2]granule, mode int) ([]byte, error) {
	if z.size < 0 {
		return dst, errors.New("lame: invalid reservoir size")
	}
	var header [44]byte // 36 bytes and the spare ones for put
	h := bitsOut{data: header[:]}
	h.put(0xfffb, 16)
	h.put(s.index<<4|4, 8)
	h.put(0x44|mode<<4, 8)
	h.put(z.begin, 9)
	h.put(0, 3)
	for _, flags := range z.reuse {
		for _, v := range flags {
			h.put(v, 1)
		}
	}
	b := s.start()
	s.drain(&b, z.pre)
	for i := range gr {
		for ch := range 2 {
			c := &z.codes[i][ch]
			h.side(c)
			b.main(c, &gr[i].xr[ch])
		}
	}
	s.drain(&b, z.post)
	copy(s.headers[s.pending][:], header[:])
	s.pending++
	// Main data must match the bit counts, or the decoder loses the stream.
	if b.n+z.size != 8*(s.left+s.pending*s.payload) {
		return dst, errors.New("lame: inconsistent bit reservoir")
	}
	return s.emit(dst, b.data[:b.n/8]), nil
}

// flush_bitstream. Fill the unspent reservoir through the last header.
func (s *stream) flush(dst []byte) []byte {
	b := s.start()
	s.drain(&b, 8*(s.left+s.pending*s.payload))
	return s.emit(dst, b.data[:b.n/8])
}
