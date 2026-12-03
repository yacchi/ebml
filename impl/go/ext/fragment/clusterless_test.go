package fragment_test

import (
	"bytes"
	"errors"
	"testing"

	"github.com/yacchi/ebml/impl/go/ext/fragment"
	"github.com/yacchi/ebml/impl/go/internal/ebmltest"
	"github.com/yacchi/ebml/impl/go/matroska"
	"github.com/yacchi/ebml/impl/go/parser"
)

// ---- WithClusterlessSegments: a Segment that ends without a Cluster ----
//
// A KVS GetMediaForFragmentList failure arrives as a Matroska document whose
// Segment carries only Tags. Without the option such a Segment yields nothing; with
// it, exactly one Fragment with a nil Cluster. The Segment is UNKNOWN-SIZE and
// preceded by an EBML header in every case, because that is the shape the field
// produces. The tag names below are arbitrary: ext/fragment reads no tag name.

// clusterlessSegment is one EBML header plus an unknown-size Segment holding only
// the given Tags.
func clusterlessSegment(tags ...ebmltest.Node) []byte {
	return synFragment(tags...)
}

// clusterSegment is one EBML header plus an unknown-size Segment with Tracks and
// one unknown-size Cluster per timestamp given.
func clusterSegment(timestamps ...uint64) []byte {
	children := []ebmltest.Node{synTracks(synTrackEntry(1, "AUDIO_FROM_CUSTOMER"))}
	for i, ts := range timestamps {
		children = append(children, synUnknownCluster(ts,
			synSimpleBlock(1, 0, []byte{byte(i), 0x01, 0x02, 0x03}),
		))
	}
	return synFragment(children...)
}

func failureSegment() []byte {
	return clusterlessSegment(
		synTags("ERROR_CODE", "ResourceNotFoundException"),
		synTags("ERROR_MESSAGE", "the fragment does not exist"),
	)
}

// shape is the part of a fragment sequence these tests compare: whether each
// fragment has a Cluster, and how many blocks it carries.
type shape struct {
	hasCluster bool
	blocks     int
	truncated  bool
}

func shapes(frags []*fragment.Fragment) []shape {
	out := make([]shape, 0, len(frags))
	for _, f := range frags {
		out = append(out, shape{hasCluster: f.Cluster != nil, blocks: len(f.Blocks), truncated: f.Truncated})
	}
	return out
}

func equalShapes(a, b []shape) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func tagStrings(f *fragment.Fragment) []string {
	var out []string
	for _, el := range f.Values(matroska.IDTagString) {
		out = append(out, el.AsString())
	}
	return out
}

func assertClusterless(t *testing.T, f *fragment.Fragment) {
	t.Helper()
	if f.Cluster != nil {
		t.Fatal("clusterless fragment has a Cluster")
	}
	if f.Blocks != nil {
		t.Fatalf("clusterless fragment has Blocks = %v, want nil", f.Blocks)
	}
	if f.Truncated {
		t.Fatal("clusterless fragment is marked Truncated; no Cluster failed to close")
	}
	if f.Segment == nil || f.Segment.ID != matroska.IDSegment {
		t.Fatalf("clusterless fragment Segment = %v, want the Segment tree", f.Segment)
	}
}

func TestClusterlessLoneSegment(t *testing.T) {
	frags := runWhole(t, failureSegment(), fragment.WithClusterlessSegments())
	if len(frags) != 1 {
		t.Fatalf("got %d fragments, want exactly 1 for the clusterless Segment", len(frags))
	}
	assertClusterless(t, frags[0])
	got := tagStrings(frags[0])
	want := []string{"ResourceNotFoundException", "the fragment does not exist"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("TagString values = %q, want %q", got, want)
	}
}

func TestClusterlessEmptySegment(t *testing.T) {
	frags := runWhole(t, clusterlessSegment(), fragment.WithClusterlessSegments())
	if len(frags) != 1 {
		t.Fatalf("got %d fragments, want 1 for a Segment with no children", len(frags))
	}
	assertClusterless(t, frags[0])
}

// TestClusterlessSequences pins order and count with and without the option over
// mixed sequences, including the case the option must leave alone: Segments that
// had a Cluster gain no extra fragment.
func TestClusterlessSequences(t *testing.T) {
	c := shape{hasCluster: true, blocks: 1}
	n := shape{}
	cases := []struct {
		name   string
		raw    []byte
		optIn  []shape
		optOut []shape
	}{
		{"lone clusterless", failureSegment(), []shape{n}, []shape{}},
		{"cluster then clusterless", ebmltest.Concat(clusterSegment(0), failureSegment()), []shape{c, n}, []shape{c}},
		{"clusterless between clusters", ebmltest.Concat(clusterSegment(0), failureSegment(), clusterSegment(1)), []shape{c, n, c}, []shape{c, c}},
		{"clusterless first", ebmltest.Concat(failureSegment(), clusterSegment(0)), []shape{n, c}, []shape{c}},
		{"one cluster", clusterSegment(0), []shape{c}, []shape{c}},
		{"multi cluster", clusterSegment(0, 1, 2), []shape{c, c, c}, []shape{c, c, c}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shapes(runWhole(t, tc.raw, fragment.WithClusterlessSegments())); !equalShapes(got, tc.optIn) {
				t.Errorf("opt-in = %+v, want %+v", got, tc.optIn)
			}
			if got := shapes(runWhole(t, tc.raw)); !equalShapes(got, tc.optOut) {
				t.Errorf("opt-out = %+v, want %+v", got, tc.optOut)
			}
		})
	}
}

// TestClusterlessKnownSizeSegment covers the declared-end close: a known-size
// Segment ends on its own size, not by a boundary or the end of input.
func TestClusterlessKnownSizeSegment(t *testing.T) {
	raw := ebmltest.Concat(
		ebmltest.Encode(synEBMLHeader(), ebmltest.Master(matroska.IDSegment, synTags("K", "V"))),
		clusterSegment(0),
	)
	a := fragment.New(fragment.WithClusterlessSegments())
	frags, err := a.Feed(raw)
	if err != nil {
		t.Fatalf("Feed: %v", err)
	}
	if len(frags) == 0 {
		t.Fatal("known-size clusterless Segment was not emitted at its declared end")
	}
	assertClusterless(t, frags[0])
	tail, err := a.Finalize()
	if err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	if got := shapes(append(frags, tail...)); !equalShapes(got, []shape{{}, {hasCluster: true, blocks: 1}}) {
		t.Fatalf("sequence = %+v", got)
	}
}

func TestClusterlessSplitInvariance(t *testing.T) {
	raw := ebmltest.Concat(clusterSegment(0), failureSegment(), clusterSegment(1, 2), clusterlessSegment())
	opt := fragment.WithClusterlessSegments()
	whole := run(t, [][]byte{raw}, opt).all()
	for name, chunks := range map[string][][]byte{
		"one byte":  splitOneByte(raw),
		"fibonacci": splitFibonacci(raw),
		"random":    splitRandom(raw, 7, 13),
	} {
		got := run(t, chunks, opt).all()
		if !equalShapes(shapes(got), shapes(whole)) {
			t.Errorf("%s: %+v, want %+v", name, shapes(got), shapes(whole))
		}
		for i := range got {
			if g, w := tagStrings(got[i]), tagStrings(whole[i]); len(g) != len(w) {
				t.Errorf("%s: fragment %d has %d TagStrings, want %d", name, i, len(g), len(w))
			}
		}
	}
}

// TestClusterlessTruncatedAfterCompletedChild: the first Tags completed, the input
// was cut inside the second. The fragment comes WITH the error, not instead of it,
// and the error stays latched.
func TestClusterlessTruncatedAfterCompletedChild(t *testing.T) {
	raw := failureSegment()
	a := fragment.New(fragment.WithClusterlessSegments())
	fromFeed, err := a.Feed(cutInside(raw, 3))
	if err != nil {
		t.Fatalf("Feed: %v", err)
	}
	if len(fromFeed) != 0 {
		t.Fatalf("Feed emitted %d fragments; the Segment never ended", len(fromFeed))
	}
	tail, err := a.Finalize()
	if !errors.Is(err, parser.ErrTruncated) || !parser.IsStructural(err) {
		t.Fatalf("Finalize error = %v, want the structural truncation", err)
	}
	if len(tail) != 1 {
		t.Fatalf("Finalize returned %d fragments, want the 1 clusterless Segment", len(tail))
	}
	assertClusterless(t, tail[0])
	if got := tagStrings(tail[0]); len(got) == 0 || got[0] != "ResourceNotFoundException" {
		t.Fatalf("TagStrings = %q, want the completed Tags first", got)
	}
	if _, again := a.Finalize(); !errors.Is(again, err) {
		t.Fatalf("later Finalize = %v, want the latched %v", again, err)
	}
	if _, again := a.Feed([]byte{0}); !errors.Is(again, err) {
		t.Fatalf("later Feed = %v, want the latched %v", again, err)
	}

	// Without the option the same cut yields the error alone.
	plain := fragment.New()
	if _, err := plain.Feed(cutInside(raw, 3)); err != nil {
		t.Fatalf("Feed: %v", err)
	}
	if frags, err := plain.Finalize(); err == nil || len(frags) != 0 {
		t.Fatalf("opt-out Finalize = %d fragments, %v; want none and the error", len(frags), err)
	}
}

// TestClusterlessTruncatedInsideFirstChild: nothing in the Segment completed, so
// there is nothing to state -- the error only.
func TestClusterlessTruncatedInsideFirstChild(t *testing.T) {
	raw := clusterlessSegment(synTags("ERROR_CODE", "ResourceNotFoundException"))
	a := fragment.New(fragment.WithClusterlessSegments())
	if _, err := a.Feed(cutInside(raw, 3)); err != nil {
		t.Fatalf("Feed: %v", err)
	}
	frags, err := a.Finalize()
	if !errors.Is(err, parser.ErrTruncated) {
		t.Fatalf("Finalize error = %v, want the truncation", err)
	}
	if len(frags) != 0 {
		t.Fatalf("Finalize returned %d fragments; no Segment child had completed", len(frags))
	}
}

// TestClusterlessNotForTruncatedCluster: a Segment whose Cluster was still open at
// the cut is salvaged as a Truncated Cluster fragment, never also as clusterless.
func TestClusterlessNotForTruncatedCluster(t *testing.T) {
	raw := clusterSegment(0)
	a := fragment.New(fragment.WithClusterlessSegments())
	if _, err := a.Feed(cutInside(raw, 2)); err != nil {
		t.Fatalf("Feed: %v", err)
	}
	frags, err := a.Finalize()
	if err == nil {
		t.Fatal("Finalize reported no error for a cut input")
	}
	if got := shapes(frags); !equalShapes(got, []shape{{hasCluster: true, truncated: true}}) {
		t.Fatalf("Finalize fragments = %+v, want only the truncated Cluster", got)
	}
}

func TestClusterlessAccessorsDoNotPanic(t *testing.T) {
	frags := runWhole(t, failureSegment(), fragment.WithClusterlessSegments())
	f := frags[0]
	_ = f.Values(matroska.IDTimestamp)
	if f.ClusterTimestamp() != 0 || f.StartTime() != 0 || f.EndTime() != 0 {
		t.Fatal("Cluster-based accessors returned non-zero on a clusterless fragment")
	}
	if f.TrackPCM(1) != nil {
		t.Fatal("TrackPCM returned data on a clusterless fragment")
	}
}

func TestClusterlessThroughReader(t *testing.T) {
	raw := ebmltest.Concat(clusterSegment(0), failureSegment())
	frags, err := collect(fragment.NewReader(bytes.NewReader(raw), fragment.WithClusterlessSegments()))
	if err != nil {
		t.Fatalf("Reader: %v", err)
	}
	if got := shapes(frags); !equalShapes(got, []shape{{hasCluster: true, blocks: 1}, {}}) {
		t.Fatalf("Reader fragments = %+v", got)
	}
	assertClusterless(t, frags[1])
}
