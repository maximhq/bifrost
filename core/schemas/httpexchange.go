package schemas

// BifrostContextKeyHTTPExchangeObserver enables observation at the provider HTTP
// boundary, before parsing or conversion. Its value is HTTPExchangeObserverFactory.
// Only exchanges through Bifrost's fasthttp transport and DoHTTPRequest are
// observed: WebSocket sessions (realtime, live and speech sessions) are not.
const BifrostContextKeyHTTPExchangeObserver BifrostContextKey = "bifrost-http-exchange-observer"

// HTTPExchangeObserverFactory creates an observer for one HTTP attempt. It may
// return nil. Callbacks run synchronously and must not block or retain byte slices
// without copying them. Implementations own storage, bounds, and redaction.
type HTTPExchangeObserverFactory func() HTTPExchangeObserver

// HTTPExchangeObserver receives body bytes, never credentials in headers or URLs.
// Bodies retain Content-Encoding; HTTP transfer framing has been removed. One
// exception: on DoHTTPRequest's net/http path, when the request sets no
// Accept-Encoding, net/http negotiates gzip and decodes it itself, so that
// response arrives decoded with an empty contentEncoding. A nil
// request body means an unobserved streaming upload; an empty slice means empty.
// Response may be called repeatedly as a stream is read, including once with nil
// data when its headers arrive. Callbacks for one attempt are serialized; Done
// runs once after the final callback and describes transport read/close failures.
type HTTPExchangeObserver interface {
	Request(contentType, contentEncoding string, body []byte)
	Response(status int, contentType, contentEncoding string, body []byte)
	Done(error)
}
