package mcpclient

// Reading a blob a server serves from an offset, as mcpserver's
// AddBlobTemplate serves it: the offset in the URI's query, the bytes
// and the offset they start at in the content.

import (
	"context"
	"fmt"
	"net/url"
	"strconv"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// blobOffsetMetaKey is the _meta key of a blob's content under which the
// server states the offset its first byte is at. mcpserver's copy,
// BlobOffsetMetaKey, is byte for byte this.
const blobOffsetMetaKey = "io.github.christopherdavenport.agenttool/offset"

// readBlob reads the blob at uri, which is the URI without its query,
// from offset, and returns its bytes and the offset of the first of
// them, which is later than offset when the server no longer keeps the
// bytes before it.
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
	at, ok := c.Meta[blobOffsetMetaKey].(float64)
	if !ok {
		return nil, 0, fmt.Errorf("%s: the blob states no offset", uri)
	}
	return c.Blob, int64(at), nil
}
