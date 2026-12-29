package server

import (
	"net/http"
	"net/netip"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/cors"
	"github.com/kelchy/go-lib/common"
	"github.com/kelchy/go-lib/log"
)

// ChiRouter - interface for chi router
type ChiRouter = chi.Router

// Router - initialized instance
type Router struct {
	Engine       *chi.Mux
	log          log.Log
	logRequest   bool
	logSkipPath  []string
	shutdown     *shutdown
	timeouts     *Timeouts
	observer     common.Observer
	traceSources []netip.Prefix
}

// CorsOptions takes in the options for CORS
type CorsOptions struct {
	Origins           []string
	Headers           []string
	AllowedOriginFunc func(r *http.Request, origin string) bool
}

// New - constructor function to initialize an instance
func New(origins []string, headers []string) (*Router, error) {
	corsOptions := &CorsOptions{
		Origins: origins,
		Headers: headers,
	}

	return NewWithCorsOptions(corsOptions)
}

// Options takes in the options for NewWithOptions
type Options struct {
	// Cors configures CORS; nil means the New defaults.
	Cors *CorsOptions
	// TrustedProxies declares the reverse proxies in front of this
	// server, as CIDR prefixes ("10.0.0.0/8") or single IPs
	// ("127.0.0.1"). Only then is X-Forwarded-For read, and only on
	// requests whose TCP peer is a trusted proxy; see ClientIP.
	// Empty (the default) trusts no forwarded header: the client IP
	// is the TCP peer address (RemoteAddr) only.
	TrustedProxies []string
	// TrustedTraceSources lists the source addresses, as CIDR
	// prefixes ("10.0.0.0/8") or single IPs, whose incoming
	// traceparent/tracestate (and baggage) headers are continued.
	// Nil (the default) trusts internal sources only: loopback and
	// private addresses (RFC 1918, IPv6 unique-local; link-local is
	// not trusted). Any other source has its trace context dropped:
	// the request starts a new root span (unless the request context
	// already holds a span) and the sampler applies its own ratio,
	// so a public client cannot force sampling or choose the trace
	// ID. A non-nil empty slice drops trace context from everyone;
	// a custom list trusts only those sources; []string{"0.0.0.0/0",
	// "::/0"} trusts everyone and is dangerous on a public listener.
	//
	// The source checked is the resolved client IP (see ClientIP):
	// the TCP peer, or the X-Forwarded-For client when the peer is
	// declared in TrustedProxies. Behind a load balancer or ingress
	// you must declare it in TrustedProxies, or the check sees the
	// proxy's private address and trusts every client behind it.
	// Declare the proxy range narrowly: a client inside it is
	// treated as another proxy hop, stays unresolved and is dropped.
	TrustedTraceSources []string
}

// NewWithCorsOptions - constructor function to initialize with cors options
func NewWithCorsOptions(corsOptions *CorsOptions) (*Router, error) {
	return NewWithOptions(&Options{Cors: corsOptions})
}

// NewWithOptions - constructor function to initialize with options
func NewWithOptions(options *Options) (*Router, error) {
	var rtr Router
	if options == nil {
		options = &Options{}
	}
	corsOptions := options.Cors
	if corsOptions == nil {
		corsOptions = &CorsOptions{}
	}
	clientIP, e := clientIPMiddleware(options.TrustedProxies)
	if e != nil {
		return &rtr, e
	}
	if options.TrustedTraceSources != nil {
		sources, e := parsePrefixes("trusted trace source", options.TrustedTraceSources)
		if e != nil {
			return &rtr, e
		}
		rtr.traceSources = sources
	}

	l, e := log.New("")
	if e != nil {
		return &rtr, e
	}
	rtr.log = l
	rtr.logRequest = true
	rtr.shutdown = &shutdown{timeout: DefaultShutdownTimeout}

	// by default middleware don't log root path which is
	// usually used by health checks
	rtr.logSkipPath = []string{"/"}
	origins := corsOptions.Origins
	if len(origins) == 0 {
		origins = []string{"http://localhost", "https://localhost"}
	}
	allowedDefault := []string{"Accept", "Authorization", "Content-Type", "X-CSRF-Token"}
	headers := corsOptions.Headers
	if len(headers) == 0 {
		headers = allowedDefault
	} else {
		headers = append(headers, allowedDefault...)
	}
	rtr.Engine = chi.NewRouter()
	rtr.Engine.Use(cors.Handler(cors.Options{
		AllowOriginFunc:  corsOptions.AllowedOriginFunc,
		AllowedOrigins:   origins,
		AllowedMethods:   []string{"GET", "POST", "PUT", "DELETE", "OPTIONS", "PATCH"},
		AllowedHeaders:   headers,
		ExposedHeaders:   []string{"Link"},
		AllowCredentials: true,
		MaxAge:           12 * 60 * 60,
	}))
	// Client IP: RemoteAddr only by default, X-Forwarded-For only from
	// declared trusted proxies (see clientIPMiddleware and ClientIP).
	// chi's old RealIP middleware mutated RemoteAddr from forwarded
	// headers unconditionally and was spoofable; it is not used.
	rtr.Engine.Use(clientIP)
	rtr.Engine.Use(rtr.catchall)
	return &rtr, nil
}

// SetLogger - changes the logger mode
func (rtr *Router) SetLogger(logtype string) {
	l, e := log.New(logtype)
	if e == nil {
		rtr.log = l
	}
}

// SetLogSkipPath - changes the middleware logging behaviour
func (rtr *Router) SetLogSkipPath(list []string) {
	rtr.logSkipPath = list
}

// SetLogRequest - changes behaviour on whether to log requests or not
func (rtr *Router) SetLogRequest(lr bool) {
	rtr.logRequest = lr
}

// Run - run and listen for http until SIGINT or SIGTERM, then shut down gracefully
// (see SetShutdown). Returns nil after a graceful shutdown
func (rtr Router) Run(proto string, hostport string) error {
	ctx, stop := signalContext()
	defer stop()
	return rtr.RunContext(ctx, proto, hostport)
}

// RunS - run and listen for https until SIGINT or SIGTERM, then shut down gracefully
// (see SetShutdown). Returns nil after a graceful shutdown
func (rtr Router) RunS(proto string, hostport string, crt string, key string) error {
	ctx, stop := signalContext()
	defer stop()
	return rtr.RunSContext(ctx, proto, hostport, crt, key)
}

// Static - function to handle and serve static files within a directory on live system
func (rtr Router) Static(urlPath string, dirPath string) {
	// do not use wildcard (*) in urlPath
	rtr.Engine.Handle(urlPath+"*", http.StripPrefix(urlPath, http.FileServer(http.Dir(dirPath))))
	// TODO: handle wildcards better
}

// StaticFs - function to handle and serve static files embedded into binary using esc
func (rtr Router) StaticFs(urlPath string, fs http.FileSystem) {
	/*
		generate a boxed static filesystem by using esc (https://github.com/mjibson/esc):
			~/go/bin/esc -o static/static.go -pkg static -ignore=".*.go" ./static
		on your project's home dir, use it like this:
			var rtr server.Router
			rtr.New([]string{})
			rtr.StaticFs("/static/", static.FS(false))
		static.FS() returns a standard http.FileSystem which you can pass to this function
	*/
	// do not use wildcard (*) in urlPath
	rtr.Engine.Handle(urlPath+"*", http.FileServer(fs))
	// TODO: handle wildcards better
}
