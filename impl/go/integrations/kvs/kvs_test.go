package kvs

import (
	"errors"
	"testing"
	"time"
)

func TestParseTimestamp(t *testing.T) {
	tests := []struct {
		input string
		want  time.Time
		ok    bool
	}{
		{"1700000000", time.Unix(1700000000, 0).UTC(), true},
		{"1700000000.512", time.Unix(1700000000, 512000000).UTC(), true},
		{"1700000000.123456789", time.Unix(1700000000, 123456789).UTC(), true},
		{"1700000000.1234567891", time.Unix(1700000000, 123456789).UTC(), true},
		{"", time.Time{}, false},
		{"abc", time.Time{}, false},
		{"1700000000.xyz", time.Time{}, false},
	}
	for _, test := range tests {
		got, err := ParseTimestamp(test.input)
		if test.ok {
			if err != nil || !got.Equal(test.want) {
				t.Errorf("ParseTimestamp(%q) = %v, %v; want %v", test.input, got, err, test.want)
			}
		} else if err == nil {
			t.Errorf("ParseTimestamp(%q) succeeded", test.input)
		}
	}
}

func TestDescribeErrorID(t *testing.T) {
	for id, want := range map[int]string{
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
	} {
		if got := DescribeErrorID(id); got != want {
			t.Errorf("DescribeErrorID(%d) = %q, want %q", id, got, want)
		}
	}
	if got := DescribeErrorID(9999); got != "" {
		t.Errorf("DescribeErrorID(9999) = %q, want empty", got)
	}
}

func TestMetadataErr(t *testing.T) {
	tests := []struct {
		name     string
		tags     map[string]string
		fragment string
		want     *StreamError
		wantMsg  string
	}{
		{
			name: "GetMedia error code and ID",
			tags: map[string]string{TagErrorCode: "Requested fragment is not found", TagErrorID: "4000"},
			want: &StreamError{Code: "Requested fragment is not found", ID: 4000},
		},
		{
			name: "GetMedia error code without ID",
			tags: map[string]string{TagErrorCode: "failure"},
			want: &StreamError{Code: "failure"},
		},
		{
			name: "GetMediaForFragmentList exception with message",
			tags: map[string]string{TagExceptionErrorCode: "404", TagExceptionMessage: "Fragment not found"},
			want: &StreamError{Code: "404", Message: "Fragment not found", Exception: true},
		},
		{
			name: "GetMediaForFragmentList exception without message",
			tags: map[string]string{TagExceptionErrorCode: "404"},
			want: &StreamError{Code: "404", Exception: true},
		},
		{
			name: "GetMediaForFragmentList exception with empty code",
			tags: map[string]string{TagExceptionErrorCode: ""},
			want: &StreamError{Code: "", Exception: true},
		},
		{
			name: "GetMedia takes precedence over GetMediaForFragmentList",
			tags: map[string]string{
				TagErrorCode:          "Requested fragment is not found",
				TagErrorID:            "4000",
				TagExceptionErrorCode: "404",
				TagExceptionMessage:   "Fragment not found",
			},
			want: &StreamError{Code: "Requested fragment is not found", ID: 4000},
		},
		{
			name:     "GetMedia error carries the document's fragment number",
			tags:     map[string]string{TagErrorCode: "failure", TagErrorID: "5000"},
			fragment: "91343852333181432392682062607743920146264772747",
			want:     &StreamError{Code: "failure", ID: 5000, FragmentNumber: "91343852333181432392682062607743920146264772747"},
		},
		{
			name:     "GetMediaForFragmentList exception carries the document's fragment number",
			tags:     map[string]string{TagExceptionErrorCode: "404"},
			fragment: "91343852333181432392682062607743920146264772747",
			want:     &StreamError{Code: "404", Exception: true, FragmentNumber: "91343852333181432392682062607743920146264772747"},
		},
		{
			name: "no error tags",
			tags: map[string]string{},
			want: nil,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			err := Metadata{FragmentNumber: test.fragment, Tags: test.tags}.Err()
			if test.want == nil {
				if err != nil {
					t.Fatalf("Err() = %#v, want nil", err)
				}
				return
			}
			got, ok := err.(*StreamError)
			if !ok {
				t.Fatalf("Err() = %#v, want *StreamError", err)
			}
			if *got != *test.want {
				t.Errorf("Err() = %+v, want %+v", *got, *test.want)
			}
		})
	}
}

func TestStreamErrorError(t *testing.T) {
	tests := []struct {
		name string
		err  *StreamError
		want string
	}{
		{
			name: "GetMedia code and ID",
			err:  &StreamError{Code: "Requested fragment is not found", ID: 4000},
			want: "kvs: stream error 4000: Requested fragment is not found",
		},
		{
			name: "GetMedia code without ID",
			err:  &StreamError{Code: "failure"},
			want: "kvs: stream error: failure",
		},
		{
			name: "exception with message",
			err:  &StreamError{Code: "404", Message: "Fragment not found"},
			want: "kvs: stream error: 404: Fragment not found",
		},
		{
			name: "exception without message",
			err:  &StreamError{Code: "404"},
			want: "kvs: stream error: 404",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if got := test.err.Error(); got != test.want {
				t.Errorf("Error() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestMetadataErrAs(t *testing.T) {
	t.Parallel()
	err := Metadata{Tags: map[string]string{TagExceptionErrorCode: "404"}}.Err()
	var se *StreamError
	if !errors.As(err, &se) {
		t.Fatalf("errors.As(%v, *StreamError) = false", err)
	}
	if se.Code != "404" {
		t.Errorf("Code = %q, want 404", se.Code)
	}
}
