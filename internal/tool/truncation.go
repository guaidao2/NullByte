package tool

import "context"

// TruncationInfo describes a model-facing cap applied by a tool. The forensic
// archive records it so a reader can tell "the tool returned everything" from
// "the tool returned a clipped view"; it never changes the model-facing output.
type TruncationInfo struct {
	Tool      string `json:"tool"`
	Truncated bool   `json:"truncated"`
	Limit     int    `json:"limit,omitempty"`
	Total     int    `json:"total,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

type truncationObserverKey struct{}

// WithTruncationObserver attaches a receiver for tool truncation metadata.
func WithTruncationObserver(ctx context.Context, observer func(TruncationInfo)) context.Context {
	if observer == nil {
		return ctx
	}
	return context.WithValue(ctx, truncationObserverKey{}, observer)
}

// ChainTruncationObserver adds an observer without replacing an outer one.
func ChainTruncationObserver(ctx context.Context, observer func(TruncationInfo)) context.Context {
	if observer == nil {
		return ctx
	}
	if existing, _ := ctx.Value(truncationObserverKey{}).(func(TruncationInfo)); existing != nil {
		return WithTruncationObserver(ctx, func(info TruncationInfo) {
			existing(info)
			observer(info)
		})
	}
	return WithTruncationObserver(ctx, observer)
}

// NotifyTruncation reports that a tool returned a clipped view.
func NotifyTruncation(ctx context.Context, info TruncationInfo) {
	observer, _ := ctx.Value(truncationObserverKey{}).(func(TruncationInfo))
	if observer != nil {
		observer(info)
	}
}
