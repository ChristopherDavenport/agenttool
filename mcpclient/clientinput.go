package mcpclient

//lint:file-ignore SA1019 roots and sampling are deprecated from protocol version 2026-07-28 and a server may still ask for them; this file answers those requests

import (
	"context"
	"errors"
	"fmt"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// clientsOwn answers a request of a round that is the client's to answer
// and not the model's: roots, and sampling.
func (s *Remote) clientsOwn(ctx context.Context, request sdk.InputRequest) (sdk.InputResponse, error) {
	switch p := request.(type) {
	case *sdk.ListRootsParams:
		roots := s.opts.host.roots
		if roots == nil {
			roots = []*sdk.Root{}
		}
		return &sdk.ListRootsResult{Roots: roots}, nil
	case *sdk.CreateMessageWithToolsParams:
		res, err := s.sample(ctx, p)
		if err != nil {
			return nil, fmt.Errorf("the server asked to sample a model (sampling/createMessage): %w", err)
		}
		return res, nil
	default:
		return nil, fmt.Errorf("the server asked for input of a kind this client does not know (%T)", p)
	}
}

// sample answers a sampling request through the host's handler.
func (s *Remote) sample(ctx context.Context, p *sdk.CreateMessageWithToolsParams) (sdk.InputResponse, error) {
	o := s.opts.clientOpts
	if o.CreateMessageWithToolsHandler != nil {
		return o.CreateMessageWithToolsHandler(ctx, &sdk.CreateMessageWithToolsRequest{Session: s.Session(), Params: p})
	}
	if o.CreateMessageHandler == nil {
		return nil, errors.New("this client has no handler for it")
	}
	base := &sdk.CreateMessageParams{
		Meta: p.Meta, IncludeContext: p.IncludeContext, MaxTokens: p.MaxTokens, Metadata: p.Metadata,
		ModelPreferences: p.ModelPreferences, StopSequences: p.StopSequences, SystemPrompt: p.SystemPrompt, Temperature: p.Temperature,
	}
	for _, m := range p.Messages {
		if len(m.Content) != 1 {
			return nil, errors.New("a message of several blocks needs a CreateMessageWithToolsHandler")
		}
		base.Messages = append(base.Messages, &sdk.SamplingMessage{Content: m.Content[0], Role: m.Role})
	}
	return o.CreateMessageHandler(ctx, &sdk.CreateMessageRequest{Session: s.Session(), Params: base})
}
