package backend

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"io"
)

type upstreamJSONReader struct {
	io.Reader
	err error
}

func (r *upstreamJSONReader) Read(p []byte) (int, error) {
	if r.err != nil {
		return 0, r.err
	}
	n, err := r.Reader.Read(p)
	if err != nil && err != io.EOF {
		r.err = err
	}
	return n, err
}

// decodeUpstreamJSON decodes the first JSON value of an upstream response.
//
// encoding/json accepts duplicate object names, which keeps the Go 1.27
// implementation off its fast path for untyped values and makes it about twice
// as slow. Calling v2 directly uses that path but rejects duplicate names, so
// replay decode failures with encoding/json, but never retry a read error.
func decodeUpstreamJSON(reader io.Reader) (any, error) {
	input := &upstreamJSONReader{Reader: reader}
	var decoded any
	var consumed bytes.Buffer
	decoder := jsontext.NewDecoder(io.TeeReader(input, &consumed), jsontext.AllowInvalidUTF8(true))
	err := jsonv2.UnmarshalDecode(decoder, &decoded)
	if err == nil {
		return decoded, nil
	}
	if input.err != nil {
		return nil, input.err
	}
	decoded = nil
	err = json.NewDecoder(io.MultiReader(&consumed, input)).Decode(&decoded)
	if err == nil {
		return decoded, nil
	}
	if input.err != nil {
		return nil, input.err
	}
	return nil, err
}
