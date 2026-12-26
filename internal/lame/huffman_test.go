package lame

import "testing"

func TestRegionCosts(t *testing.T) {
	// Cover every alphabet, escapes, and regions ending inside a band.
	var x [576]int32
	for i, limit := range [...]int32{0, 1, 2, 3, 5, 7, 15, 16, 30, 8206} {
		for j := longBands[i]; j < longBands[i+1]; j += 2 {
			x[j], x[j+1] = limit, int32(j)%(limit+1)
		}
	}
	for big := 2; big <= len(x); big += 2 {
		var costs regionCosts
		end := costs.fill(x[:big], 0)
		// Moving a pair into count1 can also remove the entire last band.
		for _, n := range []int{big, big - 2} {
			end = costs.fill(x[:n], end-1)
			peak := 0
			for i := end - 1; i >= 0; i-- {
				peak = max(peak, costs.peak[i])
				table, bits := costs.choose(i, end, peak)
				want, count := choose(x[longBands[i]:n], 0)
				if table != want || bits != count {
					t.Fatalf("lines [%d:%d] got (%d, %d), want (%d, %d)", longBands[i], n, table, bits, want, count)
				}
			}
		}
	}
}

func TestPairPrediction(t *testing.T) {
	// Force changes in both directions across every alphabet boundary.
	for _, peak := range []int32{0, 1, 2, 3, 5, 7, 15, 16, 30, 8206} {
		x := []int32{0, peak, peak, peak / 2}
		var costs regionCosts
		end := costs.fill(x, 0)
		want, bits := costs.choose(0, end, int(peak))
		for _, previous := range []int{0, 1, 3, 6, 9, 12, 14, 16, 31} {
			table, n := choose(x, previous)
			if table != want || n != bits {
				t.Fatalf("peak %d after table %d got (%d, %d), want (%d, %d)", peak, previous, table, n, want, bits)
			}
		}
	}
}

// Compare successive partial updates with forcing every region to be
// recounted. Empty regions must retain their most recent table numbers.
func TestPairCache(t *testing.T) {
	for _, kind := range []blockType{normal, start, short, stop} {
		var x [576]int32
		cached, full := huffman{kind: kind}, huffman{kind: kind}
		var prev pairCache
		for _, j := range []int{0, 38, 100, 381, 1, 39, 381, 100, 38, 39, 0, 1, 575} {
			x[j] ^= int32(j + 2)
			cached.count(x[:], &prev, j, j+1)
			full.count(x[:], &pairCache{}, 0, len(x))
			if cached != full {
				t.Fatalf("kind %d line %d got %+v, want %+v", kind, j, cached, full)
			}
		}
	}
}
