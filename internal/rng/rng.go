// Package rng provides deterministic, stateless draws.
//
// Every random decision in the simulator is keyed by (seed, entity, purpose,
// index). There is deliberately no shared generator: adding a draw for one
// newsletter recipient must never shift the outcome of another, and the
// produced data must not depend on emission order, worker count or speed.
package rng

import (
	"encoding/binary"
	"hash/fnv"
	"math"
)

// Source is a seeded, stateless draw factory. It is safe for concurrent use.
type Source struct {
	seed uint64
}

// New returns a Source for the given seed.
func New(seed uint64) *Source { return &Source{seed: seed} }

// Seed returns the seed the source was created with.
func (s *Source) Seed() uint64 { return s.seed }

// mix is the splitmix64 finalizer, used to decorrelate similar inputs.
func mix(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

// Uint64 hashes the seed together with the given parts into a 64 bit value.
func (s *Source) Uint64(parts ...string) uint64 {
	h := fnv.New64a()
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], s.seed)
	_, _ = h.Write(b[:])
	for _, p := range parts {
		_, _ = h.Write([]byte(p))
		_, _ = h.Write([]byte{0}) // separator, so ("ab","c") != ("a","bc")
	}
	return mix(h.Sum64())
}

// Float returns a value in [0,1).
func (s *Source) Float(parts ...string) float64 {
	return float64(s.Uint64(parts...)>>11) / (1 << 53)
}

// Intn returns a value in [0,n).
func (s *Source) Intn(n int, parts ...string) int {
	if n <= 0 {
		return 0
	}
	return int(s.Uint64(parts...) % uint64(n))
}

// Chance reports whether a draw of probability p succeeds.
func (s *Source) Chance(p float64, parts ...string) bool {
	return s.Float(parts...) < p
}

// Pick returns one element of list, chosen deterministically.
func (s *Source) Pick(list []string, parts ...string) string {
	if len(list) == 0 {
		return ""
	}
	return list[s.Intn(len(list), parts...)]
}

// Exp returns a draw from an exponential distribution with the given mean.
// Used for inter-arrival times.
func (s *Source) Exp(mean float64, parts ...string) float64 {
	if mean <= 0 {
		return 0
	}
	u := 1 - s.Float(parts...) // (0,1]
	return -mean * math.Log(u)
}

// Norm returns a normal draw, clamped to [lo,hi].
func (s *Source) Norm(mean, stddev, lo, hi float64, parts ...string) float64 {
	u1 := 1 - s.Float(append(parts, "n0")...) // (0,1]
	u2 := s.Float(append(parts, "n1")...)
	z := math.Sqrt(-2*math.Log(u1)) * math.Cos(2*math.Pi*u2)
	v := mean + z*stddev
	return math.Min(hi, math.Max(lo, v))
}

// LogNorm returns a log-normal draw with the given median and sigma in log
// space, clamped to [lo,hi]. Latency distributions use this.
func (s *Source) LogNorm(median, sigma, lo, hi float64, parts ...string) float64 {
	u1 := 1 - s.Float(append(parts, "ln0")...)
	u2 := s.Float(append(parts, "ln1")...)
	z := math.Sqrt(-2*math.Log(u1)) * math.Cos(2*math.Pi*u2)
	v := median * math.Exp(sigma*z)
	return math.Min(hi, math.Max(lo, v))
}

// Bytes returns n deterministic bytes, for building trace and span ids.
func (s *Source) Bytes(n int, parts ...string) []byte {
	out := make([]byte, n)
	for i := 0; i < n; i += 8 {
		w := s.Uint64(append(parts, "b", itoa(i))...)
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], w)
		copy(out[i:], b[:])
	}
	return out
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var buf [8]byte
	pos := len(buf)
	for i > 0 {
		pos--
		buf[pos] = byte('0' + i%10)
		i /= 10
	}
	return string(buf[pos:])
}
