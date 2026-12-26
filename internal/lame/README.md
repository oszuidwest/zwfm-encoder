# LAME 4.1 in Go

A Go port of the LAME 4.1 MP3 encoder. It uses only the Go standard library: no cgo, no shared library to install and no assembly.

The port covers what a radio encoder needs: 48 kHz stereo in, constant bitrate joint stereo out, 64 to 320 kbit/s, at LAME's default quality. In every comparison so far it produced the same bytes as LAME 4.1 in C on Linux, built without vector code, fast-math or fused multiply-add. [testdata/reference](testdata/reference/README.md) names the one known difference in rounding.

Not included: variable and average bitrate, other sample rates and resampling, mono and other channel modes, other quality settings, tags, decoding and ReplayGain.

## Usage

`AppendPCM` takes interleaved signed 16-bit little-endian stereo. An incomplete sample frame at the end of a call is dropped. Encoding allocates no memory while the destination slice has room. One encoder handles one stream; calls on the same encoder must not overlap, but separate encoders can run in parallel.

## Speed

CPU seconds per minute of audio on a Raspberry Pi 4 (1.8 GHz), median of three runs:

| Encoder | 128 kbit/s | 320 kbit/s |
|---|---:|---:|
| This port | 2.21 | 2.53 |
| LAME 3.100 from Debian | 2.64 | 2.58 |

## Design

- `fft.go`, `filter.go` and `mdct.go` hold the FFT, the filter bank and the MDCT.
- `analysis.go`, `psycho.go` and `mask.go` are the hearing model. They look one granule ahead to place short blocks.
- `reservoir.go`, `quantize.go`, `scale.go` and `huffman.go` divide the bits, search the gains and choose the code tables.
- `bitstream.go` writes the MP3 frames.
- `presets.go` holds the settings of each bitrate and the threshold of hearing. `partition.go` calculates the tables of the hearing model from them.
- `books.go` and `coefficients.go` are fixed tables.

The order of the floating-point operations is part of the behaviour. Products are rounded explicitly before an addition, so that processors with fused multiply-add give the same result. A change that only looks equivalent can change the MP3.

## Tests

`go test ./internal/lame` compares complete MP3 files, the calculated tables and the hearing model with checksums made by the C version. [testdata/reference](testdata/reference/README.md) describes how to build that C version and compare with it on more audio. Do that on Linux: the `powf` of macOS rounds a few values differently, which in rare cases changes a byte in the C output.

## License

LAME is licensed under the GNU Library General Public License, version 2 or later, and so is this directory. See [COPYING](COPYING), the notes of the LAME project in [LICENSE](LICENSE) and the copyright notices in the source files. LAME itself is at <https://lame.sourceforge.io/>. The port is based on `lame-4.1.tar.gz` with SHA-256 `9e429838b6f7d222c1c8b13aba22adf51a3dbb5e85ef835a1a9dc3d17967bb11`.
