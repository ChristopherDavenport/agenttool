package mcpclient

// Reading a blob a server serves from an offset, as mcpserver's
// AddBlobTemplate serves it: the offset in the URI's query, the bytes
// and the offset they start at in the content.

import (
	"context"
	"fmt"
	"math"
	"net/url"
	"strconv"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// blobOffsetMetaKey is the _meta key of a blob's content under which the
// server states the offset its first byte is at. mcpserver's copy,
// BlobOffsetMetaKey, is byte for byte this.
const blobOffsetMetaKey = "io.github.christopherdavenport.agenttool/offset"

// maxBlobOffset is the largest offset a client takes: 2^53, the largest
// whole number a JSON number carries exactly through float64.
const maxBlobOffset = 1 << 53

// readBlob reads the blob at uri, which is the URI without its query,
// from offset, and returns its bytes and the offset of the first of
// them. That offset is later than offset when the server no longer keeps
// the bytes before it, and earlier when offset is past the end, where the
// server answers from its end. A server whose offset is not a whole
// number from 0 to 2^53 is refused, since the caller places the bytes by it.
func readBlob(ctx context.Context, session *sdk.ClientSession, uri string, offset int64) ([]byte, int64, error) {
	q := url.Values{"offset": {strconv.FormatInt(offset, 10)}}
	res, err := session.ReadResource(ctx, &sdk.ReadResourceParams{URI: uri + "?" + q.Encode()})
	if err != nil {
		return nil, 0, err
	}
	if len(res.Contents) != 1 || res.Contents[0] == nil {
		return nil, 0, fmt.Errorf("%s: want one blob, got %d contents", uri, len(res.Contents))
	}
	c := res.Contents[0]
	at, err := blobOffset(uri, c.Meta[blobOffsetMetaKey])
	if err != nil {
		return nil, 0, err
	}
	return c.Blob, at, nil
}

// blobOffset checks the offset a server states for a blob's first byte:
// a JSON number that is a whole number from 0 to 2^53. A decoded JSON
// number is a float64, so anything else, a fraction or a value beyond
// 2^53 that float64 cannot place exactly, is refused and named.
func blobOffset(uri string, v any) (int64, error) {
	if v == nil {
		return 0, fmt.Errorf("%s: the blob states no offset", uri)
	}
	f, ok := v.(float64)
	if !ok {
		return 0, fmt.Errorf("%s: the blob's offset %v is not a number", uri, v)
	}
	if f != math.Trunc(f) || f < 0 || f > maxBlobOffset {
		return 0, fmt.Errorf("%s: the blob's offset %v is not a byte offset: want a whole number from 0 to 2^53", uri, f)
	}
	return int64(f), nil
}
