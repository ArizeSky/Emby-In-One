package backend

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"io"
)

// decodeUpstreamJSON decodes the first JSON value of an upstream response.
//
// encoding/json accepts duplicate object names, which keeps the Go 1.27
// implementation off its fast path for untyped values and makes it about twice
// as slow. Calling v2 directly uses that path but rejects duplicate names, so
// the bytes read are kept and any failure is decoded again by encoding/json.
// It decides both the result and the error, exactly as it did before.
func decodeUpstreamJSON(reader io.Reader) (any, error) {
	var consumed bytes.Buffer
	var decoded any
	decoder := jsontext.NewDecoder(io.TeeReader(reader, &consumed), jsontext.AllowInvalidUTF8(true))
	if err := jsonv2.UnmarshalDecode(decoder, &decoded); err == nil {
		return decoded, nil
	}
	decoded = nil
	if err := json.NewDecoder(io.MultiReader(&consumed, reader)).Decode(&decoded); err != nil {
		return nil, err
	}
	return decoded, nil
}
