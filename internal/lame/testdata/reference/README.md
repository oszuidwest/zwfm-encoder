# Comparing with LAME 4.1 in C

`TestReference` encodes the same audio with this port and with LAME 4.1 in C. It compares the complete MP3, and the spectrum and the results of the hearing model before quantization, because a small difference there often leaves the MP3 unchanged. Run it on Linux in the source directory of LAME, with `GO` set to the absolute path of `internal/lame`:

```sh
./configure --disable-shared --disable-decoder --disable-frontend
make -C libmp3lame CFLAGS="-O2 -ffp-contract=off -fno-tree-vectorize"
cc -O2 -ffp-contract=off -DHAVE_CONFIG_H -I. -Iinclude -Ilibmp3lame "$GO/testdata/reference/driver.c" libmp3lame/.libs/libmp3lame.a -lm -o driver
LAME_DRIVER="$PWD/driver" go test -C "$GO" -count=1 -run TestReference
./driver tables | sha256sum
```

The test covers every bitrate from 64 to 320, short streams around the frame boundaries and a synthetic stress signal. Set `LAME_CORPUS` to a directory with `.pcm` files (48 kHz stereo s16le) to compare real audio as well.

The checksums in `TestGolden` and `TestModel` come from the same program, with the audio of `goldenPCM`. The last command prints the checksum in `TestTables`.

The hearing model and `athAdjust` in the quantizer call `powf`, which can miss the nearest value in the last bit. With glibc 2.41 that happens in about one call of `athAdjust` in 2000. The port rounds the result of the double precision `pow`, and `driver.c` does the same when it writes the model. The MP3 comes from LAME without changes. That last bit could change an MP3 frame, but every frame compared with the Linux build above has matched. On macOS `powf` rounds differently again, which changes one of the tables and in rare cases a byte in the MP3.
