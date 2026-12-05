// Package jsonrpc implements a JSONRPC2.0 compliant server as described in https://www.jsonrpc.org/specification
package jsonrpc

import (
	"bufio"
	"bytes"
	"context"
	jsonv1 "encoding/json"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/NethermindEth/juno/utils"
	"github.com/NethermindEth/juno/utils/log"
	"github.com/sourcegraph/conc/pool"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

const (
	InvalidJSON    = -32700 // Invalid JSON was received by the server.
	InvalidRequest = -32600 // The JSON sent is not a valid Request object.
	MethodNotFound = -32601 // The method does not exist / is not available.
	InvalidParams  = -32602 // Invalid method parameter(s).
	InternalError  = -32603 // Internal JSON-RPC error.
	// ResponseTooLarge marks a call that was not executed because the batch had
	// already reached its response size limit.
	ResponseTooLarge = -32003
	// ServerBusy marks a request that was not executed because the server had no
	// free capacity
	ServerBusy = -32004
)

const bufferSize = 128

var (
	ErrInvalidID = errors.New("id should be a string or an integer")

	contextInterface = reflect.TypeOf((*context.Context)(nil)).Elem()

	// decodeOptions keeps the v1 decode rules but reports v2 errors. The v1 error
	// mode validates each value before it decodes it, which adds a full pass.
	decodeOptions = json.JoinOptions(
		jsonv1.DefaultOptionsV1(),
		jsonv1.ReportErrorsWithLegacySemantics(false),
	)
)

type Request struct {
	Version string         `json:"jsonrpc"`
	Method  string         `json:"method"`
	Params  jsontext.Value `json:"params,omitempty"`
	ID      jsontext.Value `json:"id,omitempty"` // nil when absent, which marks a notification
}

// MarshalLogObject implements [zapcore.ObjectMarshaler].
func (r *Request) MarshalLogObject(enc zapcore.ObjectEncoder) error {
	enc.AddString("jsonrpc", log.SanitizeString(r.Version))
	enc.AddString("method", log.SanitizeString(r.Method))
	if r.ID != nil {
		err := enc.AddReflected("id", r.ID)
		if err != nil {
			return err
		}
	}
	if r.Params != nil {
		err := enc.AddReflected("params", r.Params)
		if err != nil {
			return err
		}
	}
	return nil
}

type response struct {
	Version string         `json:"jsonrpc"`
	Result  any            `json:"result,omitempty"`
	Error   *Error         `json:"error,omitempty"`
	ID      jsontext.Value `json:"id"`
}

func errResponse(code int, data any) response {
	return response{Version: "2.0", Error: Err(code, data)}
}

type Error struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// CloneWithData copies the error and sets the data field on the copy
func (e *Error) CloneWithData(data any) *Error {
	dup := *e
	dup.Data = data
	return &dup
}

func Err(code int, data any) *Error {
	switch code {
	case InvalidJSON:
		return &Error{Code: InvalidJSON, Message: "Parse error", Data: data}
	case InvalidRequest:
		return &Error{Code: InvalidRequest, Message: "Invalid Request", Data: data}
	case MethodNotFound:
		return &Error{Code: MethodNotFound, Message: "Method Not Found", Data: data}
	case InvalidParams:
		return &Error{Code: InvalidParams, Message: "Invalid Params", Data: data}
	case ResponseTooLarge:
		return &Error{Code: ResponseTooLarge, Message: "Response too large", Data: data}
	case ServerBusy:
		return &Error{Code: ServerBusy, Message: ErrServerBusy.Error(), Data: data}
	default:
		return &Error{Code: InternalError, Message: "Internal error", Data: data}
	}
}

func (r *Request) isSane() error {
	if r.Version != "2.0" {
		return errors.New("unsupported RPC request version")
	}
	if r.Method == "" {
		return errors.New("no method specified")
	}

	if r.Params != nil {
		switch r.Params[0] {
		case '[', '{', 'n':
		default:
			return errors.New("params should be an array or an object")
		}
	}

	if r.ID != nil && !validID(r.ID) {
		return ErrInvalidID
	}

	return nil
}

// validID reports whether id is a valid JSON-RPC request id: a string, null,
// or a number with no fractional part.
func validID(id jsontext.Value) bool {
	// The decoder never produces an empty value, so id[0] is safe
	switch id[0] {
	case '"', 'n':
		return true
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return !bytes.Contains(id, []byte{'.'})
	default:
		return false
	}
}

type Parameter struct {
	Name     string
	Optional bool
}

type Method struct {
	Name    string
	Params  []Parameter
	Handler any

	// The method takes a context as its first parameter.
	// Set upon successful registration.
	needsContext bool

	// The number of required parameters in the method.
	// Set upon successful registration.
	requiredParamCount int
}

type Server struct {
	methods               map[string]Method
	validator             Validator
	pool                  *pool.Pool
	logger                log.StructuredLogger
	listener              EventListener
	disableBatchRequests  bool
	maxBatchElements      int
	maxBatchResponseBytes int
}

type Validator interface {
	Struct(any) error
}

// NewServer instantiates a JSONRPC server with pool
func NewServer(pool *pool.Pool, logger log.StructuredLogger) *Server {
	s := &Server{
		logger:   logger,
		methods:  make(map[string]Method),
		pool:     pool,
		listener: &SelectiveListener{},
	}

	return s
}

// WithValidator registers a validator to validate handler struct arguments
func (s *Server) WithValidator(validator Validator) *Server {
	s.validator = validator
	return s
}

// WithListener registers an EventListener
func (s *Server) WithListener(listener EventListener) *Server {
	s.listener = listener
	return s
}

// DisableBatchRequests disables batch JSON-RPC requests to the server
func (s *Server) DisableBatchRequests(forbid bool) *Server {
	s.disableBatchRequests = forbid
	return s
}

// WithMaxBatchElements sets the largest batch the server will accept. Zero or
// less disables the limit.
func (s *Server) WithMaxBatchElements(n int) *Server {
	s.maxBatchElements = n
	return s
}

// WithMaxBatchResponseBytes sets the size at which a batch stops taking on more
// work. It is a threshold rather than a hard ceiling, calls already running are
// still allowed to finish. Zero or less disables it.
func (s *Server) WithMaxBatchResponseBytes(n int) *Server {
	s.maxBatchResponseBytes = n
	return s
}

// RegisterMethods verifies and creates an endpoint that the server recognises.
//
// - name is the method name
// - handler is the function to be called when a request is received for the
// associated method. It should have (any, *jsonrpc.Error) as its return type
// - paramNames are the names of parameters in the order that they are expected
// by the handler
func (s *Server) RegisterMethods(methods ...Method) error {
	for idx := range methods {
		if err := s.registerMethod(methods[idx]); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) registerMethod(method Method) error {
	handlerT := reflect.TypeOf(method.Handler)
	if handlerT.Kind() != reflect.Func {
		return errors.New("handler must be a function")
	}
	numArgs := handlerT.NumIn()
	if numArgs > 0 {
		if handlerT.In(0).Implements(contextInterface) {
			numArgs--
			method.needsContext = true
		}
	}
	if numArgs != len(method.Params) {
		return errors.New("number of non-context function params and param names must match")
	}
	outSize := handlerT.NumOut()
	if outSize < 2 || outSize > 3 {
		return errors.New("handler must return 2 or 3 values")
	}
	if outSize == 2 && handlerT.Out(1) != reflect.TypeOf(&Error{}) {
		return errors.New("second return value must be a *jsonrpc.Error for 2 tuple handler")
	} else if outSize == 3 && handlerT.Out(2) != reflect.TypeOf(&Error{}) {
		return errors.New("third return value must be a *jsonrpc.Error for 3 tuple handler")
	}

	if outSize == 3 && handlerT.Out(1) != reflect.TypeOf(http.Header{}) {
		return errors.New("second return value must be a http.Header for 3 tuple handler")
	}

	requiredParamCount := 0
	for _, param := range method.Params {
		if !param.Optional {
			requiredParamCount++
		}
	}
	method.requiredParamCount = requiredParamCount

	// The method is valid. Mutate the appropriate fields and register on the server.
	s.methods[method.Name] = method

	return nil
}

type Conn interface {
	io.Writer
	Equal(Conn) bool
	Context() context.Context
	SubscriptionSlots
}

type connection struct {
	w         io.Writer
	slots     SubscriptionSlots
	activated <-chan struct{}
	ctx       context.Context

	// initialErr is not thread-safe. It must be set to its final value before the connection is activated.
	initialErr error
}

var _ Conn = (*connection)(nil)

func (c *connection) Write(p []byte) (int, error) {
	<-c.activated
	if c.initialErr != nil {
		return 0, fmt.Errorf("there was an error while writing the initial response: %w", c.initialErr)
	}
	return c.w.Write(p)
}

func (c *connection) Equal(other Conn) bool {
	c2, ok := other.(*connection)
	if !ok {
		return false
	}
	return c.w == c2.w
}

func (c *connection) Context() context.Context {
	return c.ctx
}

// SubscriptionSlots caps how many subscriptions one connection carries at once.
type SubscriptionSlots interface {
	// TryAcquireSubscription reserves a slot without waiting
	TryAcquireSubscription() bool
	// ReleaseSubscription returns a slot taken by TryAcquireSubscription
	ReleaseSubscription()
}

// Transport is what HandleReadWriter needs of a connection
type Transport interface {
	io.ReadWriter
	SubscriptionSlots
}

func (c *connection) TryAcquireSubscription() bool {
	return c.slots.TryAcquireSubscription()
}

func (c *connection) ReleaseSubscription() {
	c.slots.ReleaseSubscription()
}

// ConnKey the key used to retrieve the connection from the context passed to a handler.
// It is exported to allow transports to set it manually if they decide not to use HandleReadWriter, which sets it automatically.
// Manually setting the connection can be especially useful when testing handlers.
type ConnKey struct{}

// ConnFromContext returns a writable connection. The connection should
// be written in a separate goroutine, since writes from handlers are
// blocked until the initial response is sent.
func ConnFromContext(ctx context.Context) (Conn, bool) {
	conn := ctx.Value(ConnKey{})
	if conn == nil {
		return nil, false
	}
	w, ok := conn.(Conn)
	return w, ok
}

// HandleReadWriter permits methods to send messages on the connection after the server sends the initial response.
// rw must permit concurrent writes.
// A non-nil error indicates the initial response could not be sent, and that no method will be able to write the connection.
func (s *Server) HandleReadWriter(
	connCtx context.Context,
	requestTimeout time.Duration,
	rw Transport,
) error {
	activated := make(chan struct{})
	defer close(activated)
	conn := &connection{
		w:         rw,
		slots:     rw,
		activated: activated,
		ctx:       connCtx,
	}

	var (
		requestCtx context.Context
		cancel     context.CancelFunc
	)
	if requestTimeout > 0 {
		requestCtx, cancel = context.WithTimeout(connCtx, requestTimeout)
	} else {
		requestCtx, cancel = context.WithCancel(connCtx)
	}
	defer cancel()

	msgCtx := context.WithValue(requestCtx, ConnKey{}, conn)
	// header is unnecessary for read-writer(websocket)
	resp, _, err := s.HandleReader(msgCtx, rw)
	if err != nil {
		conn.initialErr = err
		return err
	}
	if resp != nil {
		if _, err = rw.Write(resp); err != nil {
			conn.initialErr = err
			return err
		}
	}
	return nil
}

// requestDecoder decodes a single request. JSON that does not fit a Request is
// an Invalid Request, not a Parse error, so on a type mismatch it records the
// error and reads the rest of the value, and only invalid JSON fails the decode.
type requestDecoder struct {
	req    Request
	window *windowBuffer
	// invalidRequest is the error data of a value that does not fit a Request
	invalidRequest string
}

func (d *requestDecoder) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	depth := dec.StackDepth()
	err := json.UnmarshalDecode(dec, &d.req)
	if err == nil || !errors.As(err, new(*json.SemanticError)) {
		return err
	}
	// Build the data now, as reading the rest can push the mismatch out of the window
	d.invalidRequest = prettyParseError(d.window, err)
	for dec.StackDepth() > depth {
		if _, err := dec.ReadToken(); err != nil {
			return err
		}
	}
	return nil
}

// HandleReader processes a request to the server
// It returns the response in a byte array, only returns an
// error if it can not create the response byte array
func (s *Server) HandleReader(ctx context.Context, reader io.Reader) ([]byte, http.Header, error) {
	var errorRecoverBuffer windowBuffer
	bufferedReader := bufio.NewReaderSize(io.TeeReader(reader, &errorRecoverBuffer), bufferSize)
	requestIsBatch := isBatch(bufferedReader)

	var resp *response
	var header http.Header

	if !requestIsBatch {
		decoder := requestDecoder{window: &errorRecoverBuffer}
		req := &decoder.req
		if jsonErr := json.UnmarshalRead(bufferedReader, &decoder, decodeOptions); jsonErr != nil {
			resp = new(errResponse(InvalidJSON, prettyParseError(&errorRecoverBuffer, jsonErr)))
		} else if decoder.invalidRequest != "" {
			resp = new(errResponse(InvalidRequest, decoder.invalidRequest))
		} else if resObject, httpHeader, handleErr := s.handleRequest(ctx, req); handleErr != nil {
			resp = new(errResponse(InvalidRequest, handleErr.Error()))
			if !errors.Is(handleErr, ErrInvalidID) {
				resp.ID = req.ID
			}
			header = httpHeader
		} else {
			resp = resObject
			header = httpHeader
		}
	} else if !s.disableBatchRequests {
		var batchReq []jsontext.Value

		if err := json.UnmarshalRead(bufferedReader, &batchReq, decodeOptions); err != nil {
			resp = new(errResponse(InvalidJSON, prettyParseError(&errorRecoverBuffer, err)))
		} else if len(batchReq) == 0 {
			resp = new(errResponse(InvalidRequest, "empty batch"))
		} else if s.maxBatchElements > 0 && len(batchReq) > s.maxBatchElements {
			resp = new(errResponse(InvalidRequest, fmt.Sprintf(
				"batch too large: %d elements, the limit is %d",
				len(batchReq), s.maxBatchElements)))
		} else {
			return s.handleBatchRequest(ctx, batchReq)
		}
	} else {
		resp = new(errResponse(InvalidRequest, "batch requests are disabled"))
	}

	if header == nil {
		header = http.Header{}
	}

	if resp == nil {
		return nil, header, nil
	}

	result, err := jsonv1.Marshal(resp)
	return result, header, err
}

//nolint:gocyclo // one loop handling every step for each request in the batch
func (s *Server) handleBatchRequest(
	ctx context.Context, batchReq []jsontext.Value,
) ([]byte, http.Header, error) {
	var (
		mutex     sync.Mutex
		responses = make([][]byte, 0, len(batchReq))
		headers   = make([]http.Header, 0, len(batchReq))
		// totalBytes mirrors what json.Marshal will emit: one byte for the closing
		// bracket plus, per element, its own length and the leading '[' or ','
		totalBytes = 1
	)

	addResponse := func(response any, header http.Header) {
		responseJSON, err := jsonv1.Marshal(response)
		if err != nil {
			s.logger.Error("failed to marshal response", zap.Error(err))
			return
		}

		mutex.Lock()
		defer mutex.Unlock()

		totalBytes += len(responseJSON) + 1
		responses = append(responses, responseJSON)
		headers = append(headers, header)
	}

	batchFull := func() bool {
		mutex.Lock()
		defer mutex.Unlock()
		return s.maxBatchResponseBytes > 0 && totalBytes >= s.maxBatchResponseBytes
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var wg sync.WaitGroup
	skipped := 0
	for _, rawReq := range batchReq {
		req := new(Request)
		if err := unmarshal(rawReq, req); err != nil {
			addResponse(errResponse(InvalidRequest, err.Error()), http.Header{})
			continue
		}

		if batchFull() {
			skipped++
			if req.ID != nil && validID(req.ID) {
				resp := errResponse(ResponseTooLarge, nil)
				resp.ID = req.ID
				addResponse(resp, http.Header{})
			}
			continue
		}

		wg.Add(1)
		s.pool.Go(func() {
			defer wg.Done()

			resp, header, err := s.handleRequest(ctx, req)
			if err != nil {
				resp = new(errResponse(InvalidRequest, err.Error()))
				if !errors.Is(err, ErrInvalidID) {
					resp.ID = req.ID
				}
			}
			// for notification request response is nil and header is irrelevant for now
			if resp != nil {
				addResponse(resp, header)
			}
		})
	}

	wg.Wait()

	if batchFull() {
		s.logger.Warn("Batch stopped at the response size limit: the rest was not processed",
			zap.Int("limit", s.maxBatchResponseBytes),
			zap.Int("skipped", skipped),
			zap.Int("elements", len(batchReq)),
		)
	}

	// merge headers
	finalHeaders := http.Header{}
	for _, header := range headers {
		for k, v := range header {
			for _, e := range v {
				finalHeaders.Add(k, e)
			}
		}
	}

	// according to the spec if there are no response objects server must not return empty array
	if len(responses) == 0 {
		return nil, finalHeaders, nil
	}

	// todo: fix batch request aggregate header
	return concatBatchResponses(responses), finalHeaders, nil
}

// unmarshal decodes data into v with decodeOptions. On failure, v1 decides:
// decodeOptions rejects some input that v1 accepts (ambiguous names, misused
// string tags), and clients need a stable error text, while v2 wraps the errors
// of unmarshal methods and picks "cannot" or "unable to" at random per process.
func unmarshal(data []byte, v any) error {
	if json.Unmarshal(data, v, decodeOptions) == nil {
		return nil
	}
	fresh := reflect.New(reflect.TypeOf(v).Elem())
	if err := jsonv1.Unmarshal(data, fresh.Interface()); err != nil {
		return err
	}
	reflect.ValueOf(v).Elem().Set(fresh.Elem())
	return nil
}

func isBatch(reader *bufio.Reader) bool {
	for n := 1; ; n++ {
		buf, err := reader.Peek(n)
		if err != nil {
			return false
		}
		switch buf[n-1] {
		case ' ', '\t', '\r', '\n':
			continue
		default:
			return buf[n-1] == '['
		}
	}
}

// concatBatchResponses builds the JSON array from elements that already valid
// JSON, so it joins bytes instead of re-encoding. json.Marshal would run every
// byte through compact() again, which is costly
func concatBatchResponses(responses [][]byte) []byte {
	size := len(responses) + 1
	for _, response := range responses {
		size += len(response)
	}

	result := make([]byte, 0, size)
	result = append(result, '[')
	for i, response := range responses {
		if i > 0 {
			result = append(result, ',')
		}
		result = append(result, response...)
	}

	return append(result, ']')
}

// TODO: add recover() to catch panics from handlers/validators and return a JSON-RPC internal error
// instead of crashing the HTTP connection
func (s *Server) handleRequest(ctx context.Context, req *Request) (*response, http.Header, error) {
	s.logger.Trace("Received request", zap.Object("req", req))

	if err := req.isSane(); err != nil {
		s.logger.Trace("Request sanity check failed", zap.Error(err))
		return nil, http.Header{}, err
	}

	res, header := s.callMethod(ctx, req)
	if req.ID == nil { // notification
		s.logger.Trace("Notification received, no response expected")
		return nil, header, nil
	}

	return res, header, nil
}

func (s *Server) callMethod(ctx context.Context, req *Request) (*response, http.Header) {
	header := http.Header{}
	res := &response{
		Version: "2.0",
		ID:      req.ID,
	}

	calledMethod, found := s.methods[req.Method]
	if !found {
		res.Error = Err(MethodNotFound, nil)
		s.logger.Trace(
			"Method not found in request",
			zap.String("method", log.SanitizeString(req.Method)),
		)
		return res, header
	}

	handlerTimer := time.Now()
	s.listener.OnNewRequest(req.Method)
	args, err := s.buildArguments(ctx, req.Params, calledMethod)
	if err != nil {
		res.Error = Err(InvalidParams, err.Error())
		s.logger.Trace("Error building arguments for RPC call", zap.Error(err))
		return res, header
	}
	defer func() {
		s.listener.OnRequestHandled(req.Method, time.Since(handlerTimer))
	}()

	tuple := reflect.ValueOf(calledMethod.Handler).Call(args)

	errorIndex := 1
	if len(tuple) == 3 {
		errorIndex = 2
		header = tuple[1].Interface().(http.Header)
	}

	if errAny := tuple[errorIndex].Interface(); !utils.IsNil(errAny) {
		res.Error = errAny.(*Error)
		if res.Error.Code == InternalError {
			s.listener.OnRequestFailed(req.Method, res.Error)
			reqJSON, _ := jsonv1.Marshal(req)
			errJSON, _ := jsonv1.Marshal(res.Error)
			s.logger.Debug(
				"Failed handling RPC request",
				zap.String("req", log.SanitizeString(string(reqJSON))),
				zap.String("res", log.SanitizeString(string(errJSON))),
			)
		}
		return res, header
	}
	res.Result = tuple[0].Interface()
	if res.Result == nil { // omitempty would drop the key, and the spec requires it
		res.Result = jsontext.Value("null")
	}

	return res, header
}

//nolint:gocyclo
func (s *Server) buildArguments(
	ctx context.Context, params jsontext.Value, method Method,
) ([]reflect.Value, error) {
	handlerType := reflect.TypeOf(method.Handler)

	numArgs := handlerType.NumIn()
	args := make([]reflect.Value, 0, numArgs)
	addContext := 0

	if method.needsContext {
		args = append(args, reflect.ValueOf(ctx))
		addContext = 1
	}

	var (
		positional []jsontext.Value
		named      map[string]jsontext.Value
	)
	if params != nil {
		var err error
		if params[0] == '[' {
			err = unmarshal(params, &positional)
		} else {
			err = unmarshal(params, &named)
		}
		if err != nil {
			return nil, err
		}
	}

	if len(positional) == 0 && len(named) == 0 {
		required := utils.Map(
			utils.Filter(method.Params, func(p Parameter) bool { return !p.Optional }),
			func(p Parameter) string { return p.Name },
		)
		if len(required) > 0 {
			return nil, fmt.Errorf("missing required params: %s", strings.Join(required, ", "))
		}

		for i := addContext; i < numArgs; i++ {
			arg := reflect.New(handlerType.In(i)).Elem()
			args = append(args, arg)
		}

		return args, nil
	}

	if positional != nil {
		// Ensure that the number of provided parameters is between required and total parameters
		if len(positional) < method.requiredParamCount || len(positional) > len(method.Params) {
			return nil, fmt.Errorf("expected between %d and %d params, got %d",
				method.requiredParamCount, len(method.Params), len(positional))
		}

		for i, param := range positional {
			v, err := s.parseParam(param, handlerType.In(i+addContext))
			if err != nil {
				return nil, err
			}
			args = append(args, v)
		}
		// Add remaining optional parameters if available
		for i := addContext + len(positional); i < numArgs; i++ {
			args = append(args, reflect.New(handlerType.In(i)).Elem())
		}
		return args, nil
	}

	for i, configuredParam := range method.Params {
		var v reflect.Value
		if param, found := named[configuredParam.Name]; found {
			var err error
			v, err = s.parseParam(param, handlerType.In(i+addContext))
			if err != nil {
				return nil, err
			}

			delete(named, configuredParam.Name)
		} else if configuredParam.Optional {
			// optional parameter
			v = reflect.New(handlerType.In(i + addContext)).Elem()
		} else {
			return nil, errors.New("missing non-optional param: " + configuredParam.Name)
		}

		args = append(args, v)
	}

	// If there are any remaining parameters in the given parameters, it means that
	// there are extra junks in the request, which could be a typo. We return an error
	// to ensure that the request only contains the expected parameters.
	remainingKeys := make([]string, 0, len(named))
	for k := range named {
		remainingKeys = append(remainingKeys, k)
	}
	if len(remainingKeys) > 0 {
		return nil, errors.New("unexpected params: " + strings.Join(remainingKeys, ", "))
	}
	return args, nil
}

func (s *Server) parseParam(param jsontext.Value, t reflect.Type) (reflect.Value, error) {
	handlerParam := reflect.New(t)
	if err := unmarshal(param, handlerParam.Interface()); err != nil {
		return reflect.ValueOf(nil), err
	}

	elem := handlerParam.Elem()
	if s.validator != nil {
		if err := s.validateParam(elem); err != nil {
			return reflect.ValueOf(nil), err
		}
	}

	return elem, nil
}

func (s *Server) validateParam(param reflect.Value) error {
	kind := param.Kind()
	switch {
	case kind == reflect.Struct ||
		(kind == reflect.Pointer && param.Elem().Kind() == reflect.Struct):
		/* struct or a struct pointer */
		if err := s.validator.Struct(param.Interface()); err != nil {
			return err
		}
	case kind == reflect.Slice || kind == reflect.Array:
		for i := range param.Len() {
			if err := s.validateParam(param.Index(i)); err != nil {
				return err
			}
		}
	case kind == reflect.Map:
		for _, key := range param.MapKeys() {
			if err := s.validateParam(param.MapIndex(key)); err != nil {
				return err
			}
		}
	}

	return nil
}
