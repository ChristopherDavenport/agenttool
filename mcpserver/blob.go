package mcpserver

// Blobs under a URI template: bytes a server serves as one resource that
// may still be growing, read from an offset. MCP reads a resource whole,
// so the offset and limit travel in the URI's query, and what MCP has no
// field for, the size so far and whether the bytes are final, travels in
// the content's _meta.

import (
	"context"
	"fmt"
	"net/url"
	"strconv"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// The _meta keys of a blob's content, namespaced as the package's other
// keys are. mcpclient reads them; its copies are byte for byte these.
const (
	// BlobSizeMetaKey is the number of bytes the source has written so far,
	// all of them, including those it no longer keeps.
	BlobSizeMetaKey = "io.github.christopherdavenport.agenttool/size"
	// BlobDoneMetaKey is true once the size is final: no byte will follow.
	BlobDoneMetaKey = "io.github.christopherdavenport.agenttool/done"
	// BlobOffsetMetaKey is the offset of the content's first byte, which
	// is later than the offset asked for when the source no longer keeps
	// the bytes before it.
	BlobOffsetMetaKey = "io.github.christopherdavenport.agenttool/offset"
)

// BlobChunk is what a [BlobSource] gives for one read.
type BlobChunk struct {
	// Data is the bytes read, at most the read's limit. Empty when the
	// offset is at or past the end.
	Data []byte
	// Offset is the offset of the first byte of Data.
	Offset int64
	// Size is the number of bytes the source has written so far, all of
	// them, including those it no longer keeps: at least Offset+len(Data).
	Size int64
	// Done reports whether Size is final. A reader that sees Done has
	// every byte the source will ever have, so the source sets it only
	// after its last write.
	Done bool
}

// BlobSource is the bytes a blob resource serves. They may grow while
// they are read.
type BlobSource interface {
	// Read returns the bytes from offset on, at most limit of them; a
	// limit of zero or less is no limit. It never blocks: a reader that
	// wants to wait waits on something else.
	Read(ctx context.Context, offset, limit int64) (BlobChunk, error)
}

// BlobSourceFunc finds the source of the blob at uri, which is the URI
// without its query. A blob that is not there is
// [sdk.ResourceNotFoundError]; any other error reads as the server's
// failure.
type BlobSourceFunc func(ctx context.Context, uri string) (BlobSource, error)

// AddBlobTemplate serves blobs under tmpl, a resource template the
// server advertises in resources/templates/list. tmpl's URITemplate is
// the blob's URI with its query, which a read sets:
//
//	agenttool://tasks/{taskId}/output{?offset,limit}
//
// A read of ...?offset=N&limit=M is answered with the bytes from offset
// N, at most M of them. An absent offset is 0; an absent limit is no
// limit. An offset or limit that is not a non-negative integer is
// refused with [jsonrpc.CodeInvalidParams]. The content is a blob
// (base64 on the wire) of tmpl's MIME type, with _meta under
// [BlobSizeMetaKey], [BlobDoneMetaKey] and [BlobOffsetMetaKey]. Its
// other query parameters are ignored.
//
// AddBlobTemplate panics on an invalid template, as the SDK's
// AddResourceTemplate does.
func AddBlobTemplate(s *sdk.Server, tmpl *sdk.ResourceTemplate, src BlobSourceFunc) {
	s.AddResourceTemplate(tmpl, func(ctx context.Context, req *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
		uri := req.Params.URI
		u, err := url.Parse(uri)
		if err != nil {
			return nil, invalidBlob(uri, err)
		}
		offset, limit, err := blobRange(u.Query())
		if err != nil {
			return nil, invalidBlob(uri, err)
		}
		base := *u
		base.RawQuery = ""
		source, err := src(ctx, base.String())
		if err != nil {
			return nil, err
		}
		if source == nil {
			return nil, fmt.Errorf("mcpserver: blob %s: no source", base.String())
		}
		chunk, err := source.Read(ctx, offset, limit)
		if err != nil {
			return nil, err
		}
		data := chunk.Data
		if data == nil {
			// An empty blob must still carry its blob member: the SDK
			// omits a nil one, and a blob content needs it.
			data = []byte{}
		}
		return &sdk.ReadResourceResult{Contents: []*sdk.ResourceContents{{
			URI:      uri,
			MIMEType: tmpl.MIMEType,
			Blob:     data,
			Meta: sdk.Meta{
				BlobSizeMetaKey:   chunk.Size,
				BlobDoneMetaKey:   chunk.Done,
				BlobOffsetMetaKey: chunk.Offset,
			},
		}}}, nil
	})
}

// blobRange reads the offset and limit of a blob's query.
func blobRange(q url.Values) (offset, limit int64, err error) {
	if v := q.Get("offset"); v != "" {
		offset, err = strconv.ParseInt(v, 10, 64)
		if err != nil || offset < 0 {
			return 0, 0, fmt.Errorf("offset %q: want a byte offset of 0 or more", v)
		}
	}
	if v := q.Get("limit"); v != "" {
		limit, err = strconv.ParseInt(v, 10, 64)
		if err != nil || limit < 0 {
			return 0, 0, fmt.Errorf("limit %q: want a byte count of 0 or more", v)
		}
	}
	return offset, limit, nil
}

func invalidBlob(uri string, err error) error {
	return &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: fmt.Sprintf("read %s: %v", uri, err)}
}
