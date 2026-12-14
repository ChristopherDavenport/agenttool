package mcpserver

import (
	"context"
	"errors"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/agenttool/mcpclient"
)

// fixedBlob is a source of data, of which it keeps the bytes from start
// on; done says whether data is all there will be.
type fixedBlob struct {
	data  []byte
	start int64
	done  bool
}

func (f fixedBlob) Read(_ context.Context, offset, limit int64) (BlobChunk, error) {
	size := int64(len(f.data))
	offset = min(max(offset, f.start), size)
	end := size
	if limit > 0 {
		end = min(end, offset+limit)
	}
	return BlobChunk{Data: f.data[offset:end], Offset: offset, Size: size, Done: f.done}, nil
}

const blobBase = "agenttool://blob/"

func blobTestServer(t *testing.T) *sdk.Server {
	t.Helper()
	srv, err := NewServer("blob", "0")
	if err != nil {
		t.Fatal(err)
	}
	sources := map[string]BlobSource{
		"growing": fixedBlob{data: []byte("0123456789")},
		"done":    fixedBlob{data: []byte("abc"), done: true},
		"dropped": fixedBlob{data: []byte("0123456789"), start: 4},
		"empty":   fixedBlob{done: true},
	}
	AddBlobTemplate(srv, &sdk.ResourceTemplate{URITemplate: blobBase + "{name}{?offset,limit}", Name: "blob", MIMEType: "text/plain"},
		func(_ context.Context, uri string) (BlobSource, error) {
			name := uri[len(blobBase):]
			src, ok := sources[name]
			if !ok {
				return nil, sdk.ResourceNotFoundError(uri)
			}
			return src, nil
		})
	return srv
}

func blobClient(t *testing.T, srv *sdk.Server) *mcpclient.Remote {
	t.Helper()
	ctx := context.Background()
	st, ct := sdk.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	r, err := mcpclient.Connect(ctx, ct)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

func TestAddBlobTemplate(t *testing.T) {
	r := blobClient(t, blobTestServer(t))
	cases := []struct {
		name       string
		uri        string
		want       string
		wantOffset int64
		wantSize   int64
		wantDone   bool
		wantErr    int64 // a jsonrpc code, 0 for none
	}{
		{name: "whole from zero", uri: blobBase + "growing", want: "0123456789", wantSize: 10},
		{name: "explicit zero offset", uri: blobBase + "growing?offset=0", want: "0123456789", wantSize: 10},
		{name: "middle offset", uri: blobBase + "growing?offset=4", want: "456789", wantOffset: 4, wantSize: 10},
		{name: "offset and limit", uri: blobBase + "growing?offset=4&limit=3", want: "456", wantOffset: 4, wantSize: 10},
		{name: "limit zero is no limit", uri: blobBase + "growing?offset=7&limit=0", want: "789", wantOffset: 7, wantSize: 10},
		{name: "limit past the end", uri: blobBase + "growing?offset=8&limit=50", want: "89", wantOffset: 8, wantSize: 10},
		{name: "final bytes say done", uri: blobBase + "done", want: "abc", wantSize: 3, wantDone: true},
		{name: "offset past the end", uri: blobBase + "growing?offset=99", want: "", wantOffset: 10, wantSize: 10},
		{name: "empty blob is still a blob", uri: blobBase + "empty", want: "", wantSize: 0, wantDone: true},
		{name: "bytes dropped before the offset start later", uri: blobBase + "dropped?offset=1", want: "456789", wantOffset: 4, wantSize: 10},
		{name: "other query parameters are ignored", uri: blobBase + "growing?offset=2&x=1", want: "23456789", wantOffset: 2, wantSize: 10},
		{name: "negative offset", uri: blobBase + "growing?offset=-1", wantErr: jsonrpc.CodeInvalidParams},
		{name: "offset not a number", uri: blobBase + "growing?offset=x", wantErr: jsonrpc.CodeInvalidParams},
		{name: "negative limit", uri: blobBase + "growing?limit=-2", wantErr: jsonrpc.CodeInvalidParams},
		{name: "unknown blob", uri: blobBase + "nope?offset=0", wantErr: codeResourceNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := r.Session().ReadResource(context.Background(), &sdk.ReadResourceParams{URI: tc.uri})
			if tc.wantErr != 0 {
				var je *jsonrpc.Error
				if !errors.As(err, &je) || je.Code != tc.wantErr {
					t.Fatalf("err %v, want code %d", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Contents) != 1 {
				t.Fatalf("%d contents", len(res.Contents))
			}
			c := res.Contents[0]
			if c.Blob == nil {
				t.Fatalf("no blob member: %+v", c)
			}
			if c.MIMEType != "text/plain" || c.URI != tc.uri {
				t.Fatalf("mime %q uri %q", c.MIMEType, c.URI)
			}
			if string(c.Blob) != tc.want {
				t.Fatalf("bytes %q, want %q", c.Blob, tc.want)
			}
			if got := metaNumber(t, c.Meta, BlobOffsetMetaKey); got != tc.wantOffset {
				t.Fatalf("offset %d, want %d", got, tc.wantOffset)
			}
			if got := metaNumber(t, c.Meta, BlobSizeMetaKey); got != tc.wantSize {
				t.Fatalf("size %d, want %d", got, tc.wantSize)
			}
			if done, _ := c.Meta[BlobDoneMetaKey].(bool); done != tc.wantDone {
				t.Fatalf("done %v, want %v", done, tc.wantDone)
			}
		})
	}
}

// metaNumber reads a number in a content's _meta: a JSON number arrives
// as a float64.
func metaNumber(t *testing.T, meta sdk.Meta, key string) int64 {
	t.Helper()
	f, ok := meta[key].(float64)
	if !ok {
		t.Fatalf("%s: %T %v", key, meta[key], meta[key])
	}
	return int64(f)
}

// codeResourceNotFound is the code sdk.ResourceNotFoundError carries:
// invalid params, as the MCP specification now says, since go-sdk
// deprecates its own constant for it.
const codeResourceNotFound = jsonrpc.CodeInvalidParams
