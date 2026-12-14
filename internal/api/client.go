// Package api calls the MetaCensus API's routes by name, as library-api's
// manifest declares them, with protojson bodies.
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/server/routes"
)

// Client reads its bearer token from TokenFile on each call, so a rotated
// file takes effect without a restart.
type Client struct {
	BaseURL   string
	TokenFile string
	HTTP      *http.Client
}

// Error is a refusal: the status, and the Failure's code and text.
type Error struct {
	Status int
	Code   string
	Text   string
}

func (e *Error) Error() string {
	return fmt.Sprintf("%d %s: %s", e.Status, e.Code, e.Text)
}

// ErrUnsent wraps a Call's failure before its request was sent.
var ErrUnsent = errors.New("not sent")

// Call sends in to the route named rpc and decodes its answer into out.
func (c *Client) Call(ctx context.Context, rpc string, in, out proto.Message) error {
	req, err := c.request(ctx, rpc, in)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnsent, err)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		failure := &mcv1.Failure{}
		if protojson.Unmarshal(answer, failure) != nil {
			failure.Error = string(answer)
		}
		return &Error{Status: resp.StatusCode, Code: failure.GetCode(), Text: failure.GetError()}
	}
	return protojson.UnmarshalOptions{DiscardUnknown: true}.Unmarshal(answer, out)
}

// request builds the request Call sends.
func (c *Client) request(ctx context.Context, rpc string, in proto.Message) (*http.Request, error) {
	route, err := find(rpc)
	if err != nil {
		return nil, err
	}
	token, err := c.token()
	if err != nil {
		return nil, err
	}
	body, err := protojson.Marshal(in)
	if err != nil {
		return nil, err
	}
	// Numbers decode as written: a uint64 stays digits, not 1e+06.
	var fields map[string]any
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	if err := d.Decode(&fields); err != nil {
		return nil, err
	}
	path := route.Path
	for _, p := range route.Params {
		v, ok := fields[p]
		if !ok {
			return nil, fmt.Errorf("%s: no %s", rpc, p)
		}
		path = strings.Replace(path, "{"+p+"}", url.PathEscape(fmt.Sprint(v)), 1)
	}
	query := url.Values{}
	for _, q := range route.Query {
		if v, ok := fields[q]; ok {
			query.Set(q, fmt.Sprint(v))
		}
	}
	target := strings.TrimSuffix(c.BaseURL, "/") + route.Prefix + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	var reader io.Reader
	if route.Body != "" {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, route.Method, target, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if reader != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

func (c *Client) token() (string, error) {
	data, err := os.ReadFile(c.TokenFile)
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", errors.New(c.TokenFile + " is empty")
	}
	return token, nil
}

func find(rpc string) (routes.Route, error) {
	for _, r := range routes.Routes {
		if r.RPC == rpc {
			return r, nil
		}
	}
	return routes.Route{}, fmt.Errorf("no route %s", rpc)
}
