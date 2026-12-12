package llm

import "context"

type Provider interface {
	Complete(context.Context, Request) (Response, error)
}
