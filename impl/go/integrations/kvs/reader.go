package kvs

import (
	"encoding/hex"
	"io"
	"iter"
	"maps"
	"strconv"
	"time"

	"github.com/yacchi/ebml/impl/go/ext/fragment"
	"github.com/yacchi/ebml/impl/go/ext/tags"
	"github.com/yacchi/ebml/impl/go/matroska"
)

type options struct {
	bufferSize       int
	assemblerOptions []fragment.Option
	inheritTags      bool
}

// Option configures a Reader.
type Option func(*options)

// WithBufferSize sets the read chunk size, which defaults to
// fragment.DefaultReadSize. A value <= 0 panics. It changes read granularity
// only: assembly is split-invariant, so the fragments are the same either way.
func WithBufferSize(n int) Option {
	if n <= 0 {
		panic("kvs: buffer size must be positive")
	}
	return func(o *options) { o.bufferSize = n }
}

// WithAssemblerOptions passes options through to the underlying
// ext/fragment.Assembler.
func WithAssemblerOptions(opts ...fragment.Option) Option {
	return func(o *options) { o.assemblerOptions = append(o.assemblerOptions, opts...) }
}

// WithoutTagInheritance disables per-key tag inheritance.
func WithoutTagInheritance() Option {
	return func(o *options) { o.inheritTags = false }
}

// Reader pulls one KVS fragment at a time from a raw GetMedia byte stream.
type Reader struct {
	next        func() (*fragment.Fragment, error, bool)
	stop        func()
	history     map[string]map[string]string
	inheritTags bool
	sticky      error
	returnedEOF bool
}

// NewReader reads a raw KVS GetMedia stream — concatenated unknown-size
// Matroska Segments — from r.
//
// The same Reader reads a FINITE stream of the same shape, which is what
// GetMediaForFragmentList returns for a fragment list: nothing here assumes the
// input continues, and the end of the input closes the document that was open,
// exactly as the end of a live capture does. Only the source differs.
//
// THE RETURNED READER OWNS A COROUTINE, so a caller that may stop reading before
// Next reports EOF or an error defers Close. On a live GetMedia stream that is
// the normal termination and not an exotic path.
//
// A document with no Cluster is never delivered as a fragment. Its only use here is
// the in-band failure it may state, which Next reports; a clean one is skipped.
func NewReader(r io.Reader, opts ...Option) *Reader {
	// A zero bufferSize means "unset": NewReaderSize supplies the default, so the
	// number lives in exactly one place.
	o := options{inheritTags: true}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	// The read loop, the EOF finalization and the "queued fragments first, then the
	// error" ordering all belong to ext/fragment.Reader; this package adds the KVS
	// reading of the tags and nothing else. iter.Pull2 is what turns that layer's
	// iterator back into the Next this package's API is spelled with -- kvs.Next
	// carries metadata alongside the fragment, which a range loop cannot.
	// MetadataComplete comes FIRST so a caller's own WithMetadataComplete overrides
	// it: this package knows the KVS layout, and passing that knowledge on is what it
	// is for, but it is not a decision the caller may not revisit.
	//
	// WithClusterlessSegments is always on, and no caller option can turn it off: it is
	// a setter with no value. An in-band failure from GetMediaForFragmentList may arrive
	// in a document with no Cluster, and this Reader must report it, which needs the
	// assembler to surface that document at all.
	asmOpts := append([]fragment.Option{
		fragment.WithMetadataComplete(MetadataComplete),
		fragment.WithClusterlessSegments(),
	}, o.assemblerOptions...)
	src := fragment.NewReaderSize(r, o.bufferSize, asmOpts...)
	next, stop := iter.Pull2(src.Fragments())
	return &Reader{
		next:        next,
		stop:        stop,
		history:     make(map[string]map[string]string),
		inheritTags: o.inheritTags,
	}
}

// Next returns the next completed fragment and its metadata. It returns io.EOF,
// and only io.EOF, when the stream ended cleanly.
//
// AN IN-BAND FAILURE IS REPORTED, NEVER MERELY AVAILABLE. When a fragment carries
// AWS_KINESISVIDEO_ERROR_CODE (GetMedia) or AWS_KINESISVIDEO_EXCEPTION_ERROR_CODE
// (GetMediaForFragmentList), Next hands that fragment over first and then
// returns the *StreamError, which is sticky; the stream is not read further,
// because GetMedia sends nothing after the error it reports. There is no option
// to disable this and none to enable it: a stream KVS stopped on an error must
// never be able to read as a short clean end, which is what "the caller may call
// Metadata.Err" amounted to. Metadata.Err still answers for the fragment itself,
// for a caller that wants the failure alongside the document that carried it.
//
// A failure in a document with no Cluster IS reported too. GetMediaForFragmentList
// can state one there, and such a document assembles no fragment, so there is
// nothing to hand over first: Next returns the *StreamError directly, with a nil
// fragment and a zero Metadata. A document with no Cluster and no error is skipped
// silently, and Next moves on to the next one.
//
// A FAILURE NEVER DISCARDS THE FRAGMENTS THAT PRECEDED IT -- including, at EOF,
// the Cluster that a stream cut mid-element left open, which arrives marked
// fragment.Fragment.Truncated. That ordering is ext/fragment.Reader's, not
// restated here: the fragments are delivered by the calls that follow and the
// error is reported once they run out, so a dropped GetMedia connection costs the
// caller only the bytes that never arrived. Once reported the error is sticky.
func (r *Reader) Next() (*fragment.Fragment, Metadata, error) {
	var zero Metadata
	// The sticky error is checked FIRST because Close also exhausts the Reader:
	// a caller that latched a failure and then deferred Close must keep being told
	// the failure, never a clean end. Neither guard can be reached from the other's
	// path without Close, so the order only matters after one.
	if r.sticky != nil {
		return nil, zero, r.sticky
	}
	if r.returnedEOF {
		return nil, zero, io.EOF
	}
	// A clusterless document never leaves this loop as a fragment. It is consumed here
	// and only its error, if it states one, leaves the call. This is a loop rather than
	// a recursive call because a stream may carry any number of clean clusterless
	// documents in a row.
	for {
		f, err, ok := r.next()
		if !ok {
			// The iterator ended, which is the clean end of the input: everything it had
			// assembled has already been handed over.
			r.stop()
			r.returnedEOF = true
			return nil, zero, io.EOF
		}
		if err != nil {
			r.sticky = err
			r.stop()
			return nil, zero, err
		}
		m := r.metadata(f)
		if f.Cluster == nil {
			// The document has no fragment to hand over, so a failure in it is returned
			// directly. It is latched all the same, for the same reason as below: the
			// stream is not read further once it has been stated.
			streamErr := m.Err()
			if streamErr == nil {
				continue
			}
			r.sticky = streamErr
			r.stop()
			return nil, zero, streamErr
		}
		if streamErr := m.Err(); streamErr != nil {
			// GetMedia has reported a failure in-band and this document is the last one
			// it will send, so the pull is stopped here. The error is LATCHED rather than
			// returned with the fragment: a caller that leaves the loop on a non-nil
			// error has then already received every fragment, including this one, which
			// is the ordering the truncated tail uses for the same reason.
			r.sticky = streamErr
			r.stop()
		}
		return f, m, nil
	}
}

// Close releases the pull coroutine Next drives. It returns a nil error always,
// and is spelled to return one so a Reader satisfies io.Closer and reads at the
// call site as the ordinary defer:
//
//	rd := kvs.NewReader(body)
//	defer rd.Close()
//
// IT DOES NOT CLOSE THE UNDERLYING READER, which the caller owns and whose
// lifetime — an HTTP response body's, typically — this package knows nothing
// about. That is the one reading the name invites and it is wrong; nothing here
// touches the source.
//
// Close is what makes an EARLY STOP releasable at all. Next releases the
// coroutine itself when the stream ends, fails, or latches an in-band
// *StreamError, so a loop that runs to one of those need not call Close and
// loses nothing by doing so anyway. A caller that leaves the loop before then —
// end of speech detected, context cancelled, its own consumer gone — has no
// other way: the coroutine is parked in the iterator's yield, not in a Read, so
// closing the source does not wake it.
//
// It is safe to call more than once and after Next has already reported EOF or
// an error. It does not discard a latched failure: Next keeps reporting a sticky
// error after Close, and otherwise reports io.EOF.
//
// THE ONE CONSTRAINT IS iter.Pull2's. Close must not run concurrently with Next,
// so it belongs on the goroutine that drives the loop.
func (r *Reader) Close() error {
	r.stop()
	r.returnedEOF = true
	return nil
}

func (r *Reader) metadata(f *fragment.Fragment) Metadata {
	pairs := tags.Read(f.Segment).All(tags.Target{})
	if r.inheritTags {
		pairs = r.effectiveTags(f, pairs)
	}
	m := Metadata{Tags: pairs}
	m.FragmentNumber = pairs[TagFragmentNumber]
	m.ContinuationToken = pairs[TagContinuationToken]
	if millis, err := strconv.ParseInt(pairs[TagMillisBehindNow], 10, 64); err == nil {
		m.MillisBehindNow = time.Duration(millis) * time.Millisecond
	}
	if t, err := ParseTimestamp(pairs[TagProducerTimestamp]); err == nil {
		m.ProducerTimestamp = t
	}
	if t, err := ParseTimestamp(pairs[TagServerTimestamp]); err == nil {
		m.ServerTimestamp = t
	}
	return m
}

func (r *Reader) effectiveTags(f *fragment.Fragment, pairs map[string]string) map[string]string {
	value := f.Value(matroska.IDSegmentUUID)
	if value == nil {
		return pairs
	}
	uuid := hex.EncodeToString(value.Bytes())
	effective := make(map[string]string, len(r.history[uuid])+len(pairs))
	for name, tag := range r.history[uuid] {
		effective[name] = tag
	}
	for name, tag := range pairs {
		effective[name] = tag
	}
	// The caller owns the map it is handed, so the history keeps one of its own.
	// Sharing a single map would let a consumer that edits Metadata.Tags rewrite
	// what every later fragment of the same Segment inherits.
	r.history[uuid] = maps.Clone(effective)
	return effective
}
