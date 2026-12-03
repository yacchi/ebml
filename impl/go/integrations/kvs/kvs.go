// Package kvs interprets the metadata Amazon Kinesis Video Streams (KVS)
// carries in a Matroska fragment stream, on top of the core library's
// ext/fragment. It reads bytes a caller already obtained -- there is no
// GetMedia API wrapper here and no AWS SDK dependency at all.
//
// That is a standing rule of the integrations layer this package belongs to and
// not a state it happens to be in: API calls, paging and reconnection stay with
// the caller, and a consumer deciding how much of the AWS orchestration to own
// may rely on this package never taking any of it. The rule, and what it would
// take to move it, is in go/integrations/doc.go.
//
// The bytes may come from a live GetMedia response or from the finite result of
// GetMediaForFragmentList; see NewReader.
//
// This package is not affiliated with, endorsed by, or sponsored by Amazon Web
// Services; the service name appears here descriptively only.
package kvs

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/yacchi/ebml/impl/go/ext/fragment"
	"github.com/yacchi/ebml/impl/go/ext/tags"
	"github.com/yacchi/ebml/impl/go/matroska"
	"github.com/yacchi/ebml/impl/go/parser"
)

// The SimpleTag names KVS writes into the metadata of the fragment stream. They
// are ordinary Matroska tags: ext/fragment reads them without knowing any of
// this, and naming them is what this package is for.
//
// The first five are GetMedia's per-chunk tags, added to every chunk it returns.
// TagErrorCode and TagErrorID are what GetMedia adds when it stops on an error.
// TagExceptionErrorCode and TagExceptionMessage are what GetMediaForFragmentList
// writes when it fails, possibly in a document with no Cluster.
const (
	TagContinuationToken  = "AWS_KINESISVIDEO_CONTINUATION_TOKEN"
	TagMillisBehindNow    = "AWS_KINESISVIDEO_MILLIS_BEHIND_NOW"
	TagFragmentNumber     = "AWS_KINESISVIDEO_FRAGMENT_NUMBER"
	TagServerTimestamp    = "AWS_KINESISVIDEO_SERVER_TIMESTAMP"
	TagProducerTimestamp  = "AWS_KINESISVIDEO_PRODUCER_TIMESTAMP"
	TagErrorCode          = "AWS_KINESISVIDEO_ERROR_CODE"
	TagErrorID            = "AWS_KINESISVIDEO_ERROR_ID"
	TagExceptionErrorCode = "AWS_KINESISVIDEO_EXCEPTION_ERROR_CODE"
	TagExceptionMessage   = "AWS_KINESISVIDEO_EXCEPTION_MESSAGE"
)

// MetadataComplete reports that a pending fragment's Segment-level metadata is
// settled, for use as ext/fragment.WithMetadataComplete. It is the KVS knowledge
// that ext/fragment deliberately lacks: a fragment carrying
// AWS_KINESISVIDEO_CONTINUATION_TOKEN is taken to have all the metadata its
// document will ever state.
//
// Without it, ext/fragment must wait for the next Cluster to know that no further
// Tags follow, and a stream with one Cluster per document -- which is what GetMedia
// sends -- makes that a wait of one whole fragment. With it there is no wait: the
// token arrives a few hundred bytes after the Cluster it belongs to.
//
// WHAT THIS RESTS ON. The continuation token is written by the SERVICE rather
// than by a producer, and across every capture examined -- 112 fragments, one
// producer, no exceptions -- it was the last tag of its document. Which producer
// is not recorded here: it identifies somebody's deployment and changes nothing
// about the inference, which turns on the token coming from the service at all.
// That the same holds for every producer is an inference from where
// the tag comes from, not something this library has observed. The predicate is
// safe under that uncertainty because it is one-directional: an input whose token
// arrives before some other Tags element simply does not release early, and falls
// back to ext/fragment's element-agnostic default. The failure mode is a slower
// release, never a fragment missing metadata.
//
// It is passed by NewReader already; a caller assembling fragments itself passes it
// to ext/fragment.New, exactly as it would pass matroska.StreamBoundary to
// parser.WithBoundary.
func MetadataComplete(pending *fragment.Fragment, completed parser.ElementID) bool {
	if completed != matroska.IDTags {
		return false
	}
	_, ok := tags.Read(pending.Segment).Get(tags.Target{}, TagContinuationToken)
	return ok
}

// Metadata is the typed view of one fragment's AWS tags. Every field is the
// zero value when its tag is absent; a fragment carrying no Tags element at all
// yields a zero Metadata with a non-nil, possibly empty, Tags map.
type Metadata struct {
	FragmentNumber    string
	ProducerTimestamp time.Time
	ServerTimestamp   time.Time
	ContinuationToken string
	MillisBehindNow   time.Duration
	Tags              map[string]string
}

// StreamError is the in-band failure reported by a KVS fragment stream. It is
// either the failure GetMedia reports through AWS_KINESISVIDEO_ERROR_CODE and
// AWS_KINESISVIDEO_ERROR_ID, or the failure GetMediaForFragmentList reports
// through AWS_KINESISVIDEO_EXCEPTION_ERROR_CODE and
// AWS_KINESISVIDEO_EXCEPTION_MESSAGE.
//
// ID is 0 for a GetMediaForFragmentList failure, and also for a GetMedia failure
// without AWS_KINESISVIDEO_ERROR_ID. Message is set only from
// AWS_KINESISVIDEO_EXCEPTION_MESSAGE: it is empty for GetMedia, and empty when
// that tag is absent. ID alone therefore cannot tell the two APIs apart;
// Exception does.
type StreamError struct {
	Code    string
	ID      int
	Message string

	// Exception is true when the failure came from the GetMediaForFragmentList
	// pair (AWS_KINESISVIDEO_EXCEPTION_*), and false for the GetMedia pair.
	Exception bool

	// FragmentNumber is AWS_KINESISVIDEO_FRAGMENT_NUMBER of the document that
	// carried the failure, or "" when that document had none. It is the only
	// place the number survives for a document without a Cluster, which
	// Reader.Next never hands over as a fragment.
	FragmentNumber string
}

func (e *StreamError) Error() string {
	var s string
	if e.ID == 0 {
		s = fmt.Sprintf("kvs: stream error: %s", e.Code)
	} else {
		s = fmt.Sprintf("kvs: stream error %d: %s", e.ID, e.Code)
	}
	if e.Message != "" {
		s += ": " + e.Message
	}
	return s
}

var errorDescriptions = map[int]string{
	3002: "Error writing to the stream",
	4000: "Requested fragment is not found",
	4500: "Access denied for the stream's KMS key",
	4501: "Stream's KMS key is disabled",
	4502: "Validation error on the stream's KMS key",
	4503: "KMS key specified in the stream is unavailable",
	4504: "Invalid usage of the KMS key specified in the stream",
	4505: "Invalid state of the KMS key specified in the stream",
	4506: "Unable to find the KMS key specified in the stream",
	5000: "Internal error",
}

// DescribeErrorID returns the meaning AWS documents for a GetMedia error ID,
// or "" for an ID that is not documented.
func DescribeErrorID(id int) string {
	return errorDescriptions[id]
}

// Err reports the in-band failure this fragment carries, or nil.
//
// The tags belong to two APIs. GetMedia reports a failure through
// AWS_KINESISVIDEO_ERROR_CODE and AWS_KINESISVIDEO_ERROR_ID; GetMediaForFragmentList
// reports one through AWS_KINESISVIDEO_EXCEPTION_ERROR_CODE and
// AWS_KINESISVIDEO_EXCEPTION_MESSAGE. When both pairs are present, the GetMedia
// pair takes precedence and the GetMediaForFragmentList pair is ignored.
//
// Err returns non-nil whenever AWS_KINESISVIDEO_ERROR_CODE is present, even if
// AWS_KINESISVIDEO_ERROR_ID is missing. Otherwise it returns non-nil whenever
// AWS_KINESISVIDEO_EXCEPTION_ERROR_CODE is present, even with an empty value.
//
// A Reader caller need not call it to be told: Reader.Next reports the same
// failure itself, right after the fragment that carried it. This is for reading
// the failure off one fragment, not for discovering it.
func (m Metadata) Err() error {
	if code, ok := m.Tags[TagErrorCode]; ok {
		id, _ := strconv.Atoi(m.Tags[TagErrorID])
		return &StreamError{Code: code, ID: id, FragmentNumber: m.FragmentNumber}
	}
	if code, ok := m.Tags[TagExceptionErrorCode]; ok {
		return &StreamError{
			Code:           code,
			Message:        m.Tags[TagExceptionMessage],
			Exception:      true,
			FragmentNumber: m.FragmentNumber,
		}
	}
	return nil
}

// ParseTimestamp converts an AWS_KINESISVIDEO_PRODUCER_TIMESTAMP or
// AWS_KINESISVIDEO_SERVER_TIMESTAMP value — a decimal seconds-since-epoch
// string with an optional fractional part — into a UTC time.Time. Up to 9
// fractional digits are honored as nanoseconds; extra digits are truncated.
//
// Both halves must be unsigned decimal digits. A negative value is rejected
// rather than interpreted: KVS times an event since the Unix epoch and never
// emits one, and reading "-1.5" as a signed second plus an unsigned fraction
// would yield -0.5s, so accepting the sign would mean returning a wrong time
// for the one input that could carry it.
func ParseTimestamp(s string) (time.Time, error) {
	intPart, fracPart := s, ""
	if i := strings.IndexByte(s, '.'); i >= 0 {
		intPart, fracPart = s[:i], s[i+1:]
	}
	sec, err := strconv.ParseUint(intPart, 10, 63)
	if err != nil {
		return time.Time{}, fmt.Errorf("kvs: timestamp %q: %w", s, err)
	}
	var nsec uint64
	if fracPart != "" {
		if len(fracPart) > 9 {
			fracPart = fracPart[:9]
		}
		frac, err := strconv.ParseUint(fracPart, 10, 64)
		if err != nil {
			return time.Time{}, fmt.Errorf("kvs: timestamp %q: %w", s, err)
		}
		for i := len(fracPart); i < 9; i++ {
			frac *= 10
		}
		nsec = frac
	}
	return time.Unix(int64(sec), int64(nsec)).UTC(), nil
}
