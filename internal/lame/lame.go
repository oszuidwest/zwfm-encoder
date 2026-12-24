/*
 *      LAME MP3 encoding engine
 *
 *      Copyright (c) 1999-2000 Mark Taylor
 *      Copyright (c) 2000-2005 Takehiro Tominaga
 *      Copyright (c) 2000-2019 Robert Hegemann
 *      Copyright (c) 2000-2005 Gabriel Bouvigne
 *      Copyright (c) 2000-2004 Alexander Leidinger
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
 */
// Adapted to Go in December 2026 from the LAME 4.1 input and flush paths.
// Bitrate selection from util.c, Copyright (c) 1999 Albert L Faber
// and Copyright (c) 2000-2005 Alexander Leidinger.

// Package lame encodes 48 kHz stereo s16le PCM as joint-stereo CBR MP3.
package lame

import (
	"encoding/binary"
	"errors"
)

// Version is the LAME release this port follows.
const Version = "4.1"

// Encoder owns one stream. Serialize calls on a given encoder.
type Encoder struct {
	model    analyzer
	q        quantizer
	out      stream
	pcm      [2][1904]float32
	buffered int
	ended    bool
}

// NewEncoder selects the nearest MPEG-1 rate, rounding ties downward.
func NewEncoder(kbit int) (*Encoder, error) {
	if kbit < 64 || kbit > 320 {
		return nil, errors.New("lame: bitrate outside 64–320 kbit/s")
	}
	index := 0
	for index+1 < len(presets) && 2*kbit > presets[index].rate+presets[index+1].rate {
		index++
	}
	p := &presets[index]
	e := &Encoder{buffered: 528} // ENCDELAY - MDCTDELAY
	e.model.init(p)
	// optimum_bandwidth runs before FindNearestBitrate. The bandwidth
	// lookup rounds midpoint ties up, the MPEG bitrate lookup rounds down.
	if index+1 < len(presets) && 2*kbit == p.rate+presets[index+1].rate {
		e.model.cutoff = presets[index+1].cutoff
	}
	e.q.init(p)
	e.out.index = index + 5
	e.out.payload = 3*p.rate - 36
	return e, nil
}

func (e *Encoder) frame(dst []byte) ([]byte, error) {
	var gr [2]granule
	mode := e.model.frame(&e.pcm, &gr)
	e.q.encode(&gr, mode, e.model.ath)
	for ch := range 2 {
		e.buffered = copy(e.pcm[ch][:], e.pcm[ch][1152:])
	}
	return e.out.write(dst, &e.q, &gr, mode)
}

// loadPCM splits interleaved samples and applies the volume of the preset.
func loadPCM(pcm []byte, scale float32, left, right []float32) {
	for i := range left {
		v := binary.LittleEndian.Uint32(pcm[4*i:])
		left[i] = mul(float32(int16(v)), scale)
		right[i] = mul(float32(int16(v>>16)), scale)
	}
}

// AppendPCM appends output to dst. Each input frame holds a left and
// right sample. A trailing partial frame is dropped. Set end on the last call.
func (e *Encoder) AppendPCM(dst, pcm []byte, end bool) ([]byte, error) {
	if e.ended {
		if end && len(pcm) == 0 {
			return dst, nil
		}
		return dst, errors.New("lame: stream already flushed")
	}
	var err error
	for len(pcm) >= 4 {
		n := min(len(pcm)/4, len(e.pcm[0])-e.buffered)
		scale := e.model.preset.scale
		loadPCM(pcm, scale, e.pcm[0][e.buffered:][:n], e.pcm[1][e.buffered:][:n])
		pcm = pcm[4*n:]
		e.buffered += n
		if e.buffered == len(e.pcm[0]) {
			dst, err = e.frame(dst)
			if err != nil {
				e.ended = true
				return dst, err
			}
		}
	}
	if !end {
		return dst, nil
	}
	e.ended = true
	// lame_encode_flush. Include one delay frame plus any partial input.
	frames := 1 + (e.buffered-528+1151)/1152
	for range frames {
		for ch := range 2 {
			clear(e.pcm[ch][e.buffered:])
		}
		dst, err = e.frame(dst)
		if err != nil {
			return dst, err
		}
	}
	return e.out.flush(dst), nil
}
