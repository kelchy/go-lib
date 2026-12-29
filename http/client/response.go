package client

import (
	"io"
	"bytes"
	"net/http"
	"encoding/json"
	"errors"
	"github.com/kelchy/go-lib/log"
)

// ErrResponseTooLarge means the response body exceeded SetMaxResponseSize.
var ErrResponseTooLarge = errors.New("http/client: response body exceeds maximum size")

// parseLimited checks the complete bounded body before parsing, including any
// trailing bytes after the first JSON value. Existing exported parsers stay unlimited.
func (r *Res) parseLimited(max int64, isJSON bool) {
	defer func() { _ = r.Response.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(r.Response.Body, max))
	if err == nil && int64(len(data)) == max {
		// Probe separately to avoid overflowing max+1 at MaxInt64.
		var extra [1]byte
		var n int
		n, err = io.ReadFull(r.Response.Body, extra[:])
		if n > 0 {
			r.Error = ErrResponseTooLarge
			return
		}
		if err == io.EOF {
			err = nil
		}
	}
	if err != nil {
		r.Error = err
		return
	}
	if isJSON {
		var value json.RawMessage
		if err := json.NewDecoder(bytes.NewReader(data)).Decode(&value); err != nil {
			r.Error = err
			return
		}
		r.JSON = value
	} else {
		r.HTML = string(data)
	}
}

// Res - response instance from http call
type Res struct {
	Response	http.Response
	Error		error
	log		log.Log
	HTML		string
	JSON		json.RawMessage
}

// HTMLparse - method to return the html content of response
func (r *Res) HTMLparse() {
	var data bytes.Buffer
	if r.Error != nil {
		return
	}
	defer func() { _ = r.Response.Body.Close() }()
	_, e := io.Copy(&data, r.Response.Body)
	if e != nil {
		r.Error = e
		return
	}
	r.HTML = data.String()
}

// JSONparse - method to return the json content of response
func (r *Res) JSONparse() {
	var data json.RawMessage
	if r.Error != nil {
		return
	}
	defer func() { _ = r.Response.Body.Close() }()
	e := json.NewDecoder(r.Response.Body).Decode(&data)
	if e != nil {
		r.Error = e
		return
	}
	r.JSON = data
}
