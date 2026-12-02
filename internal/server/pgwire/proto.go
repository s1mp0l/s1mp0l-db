package pgwire

import (
	"bytes"
	"encoding/binary"
	"io"

	"github.com/s1mp0l/s1mp0l-db/internal/errs"
)

// Protocol constants.
const (
	protocolV3      = 3 << 16 // 196608
	sslRequestCode  = 80877103
	gssRequestCode  = 80877104
	cancelRequestCd = 80877102

	// maxStartupLen bounds the startup packet (PostgreSQL's MAX_STARTUP_PACKET_LENGTH).
	maxStartupLen = 10000
	// maxSmallMsg bounds messages that never carry data (PostgreSQL's
	// PQ_SMALL_MESSAGE_LIMIT), maxLargeMsg the others (PQ_LARGE_MESSAGE_LIMIT).
	maxSmallMsg = 10000
	maxLargeMsg = 1<<30 - 1
)

// SQLSTATE codes of the protocol layer.
const (
	codeProtocolViolation       errs.Code = "08P01"
	codeAdminShutdown           errs.Code = "57P01"
	codeTooManyConnections      errs.Code = "53300"
	codeInvalidAuthorization    errs.Code = "28000"
	codeInvalidPassword         errs.Code = "28P01"
	codeInvalidCatalogName      errs.Code = "3D000"
	codeInvalidCursorName       errs.Code = "34000"
	codeDuplicateCursor         errs.Code = "42P03"
	codeInvalidSQLStatementName errs.Code = "26000"
	codeInvalidBinaryRep        errs.Code = "22P03"
	codeUndefinedFunction       errs.Code = "42883"
)

// Frontend message types.
const (
	msgBind      = 'B'
	msgClose     = 'C'
	msgDescribe  = 'D'
	msgExecute   = 'E'
	msgFlush     = 'H'
	msgParse     = 'P'
	msgQuery     = 'Q'
	msgSync      = 'S'
	msgTerminate = 'X'
	msgPassword  = 'p'
	msgFuncCall  = 'F'
	msgCopyData  = 'd'
	msgCopyDone  = 'c'
	msgCopyFail  = 'f'
)

// protoError is an error in a client message. Fatal errors end the
// connection (PostgreSQL's FATAL); others are reported as ERROR.
type protoError struct {
	fatal bool
	err   *errs.Error
}

func (e *protoError) Error() string       { return e.err.Error() }
func (e *protoError) Unwrap() error       { return e.err }
func (e *protoError) SQLState() errs.Code { return e.err.Code }
func protoErr(format string, args ...any) error {
	return &protoError{err: errs.New(codeProtocolViolation, format, args...)}
}
func fatalErr(code errs.Code, format string, args ...any) error {
	return &protoError{fatal: true, err: errs.New(code, format, args...)}
}

// msgReader decodes the body of a message.
type msgReader struct {
	b   []byte
	err error
}

func (r *msgReader) fail(msg string) {
	if r.err == nil {
		r.err = protoErr("%s", msg)
	}
	r.b = nil
}

func (r *msgReader) byte() byte {
	if len(r.b) < 1 {
		r.fail("insufficient data left in message")
		return 0
	}
	c := r.b[0]
	r.b = r.b[1:]
	return c
}

func (r *msgReader) int16() int {
	if len(r.b) < 2 {
		r.fail("insufficient data left in message")
		return 0
	}
	v := int16(binary.BigEndian.Uint16(r.b))
	r.b = r.b[2:]
	return int(v)
}

func (r *msgReader) int32() int32 {
	if len(r.b) < 4 {
		r.fail("insufficient data left in message")
		return 0
	}
	v := int32(binary.BigEndian.Uint32(r.b))
	r.b = r.b[4:]
	return v
}

// string reads a NUL-terminated string.
func (r *msgReader) string() string {
	i := bytes.IndexByte(r.b, 0)
	if i < 0 {
		r.fail("invalid string in message")
		return ""
	}
	s := string(r.b[:i])
	r.b = r.b[i+1:]
	return s
}

func (r *msgReader) bytes(n int) []byte {
	if n < 0 || n > len(r.b) {
		r.fail("insufficient data left in message")
		return nil
	}
	b := r.b[:n:n]
	r.b = r.b[n:]
	return b
}

// end checks that the whole message was consumed.
func (r *msgReader) end() error {
	if r.err == nil && len(r.b) > 0 {
		r.err = protoErr("invalid message format")
	}
	return r.err
}

// msgWriter builds backend messages.
type msgWriter struct {
	buf   []byte
	start int // offset of the current message's type byte
}

func (w *msgWriter) begin(typ byte) {
	w.start = len(w.buf)
	w.buf = append(w.buf, typ, 0, 0, 0, 0)
}

func (w *msgWriter) finish() {
	binary.BigEndian.PutUint32(w.buf[w.start+1:], uint32(len(w.buf)-w.start-1))
}

func (w *msgWriter) byte(c byte)   { w.buf = append(w.buf, c) }
func (w *msgWriter) int16(v int)   { w.buf = binary.BigEndian.AppendUint16(w.buf, uint16(v)) }
func (w *msgWriter) int32(v int32) { w.buf = binary.BigEndian.AppendUint32(w.buf, uint32(v)) }
func (w *msgWriter) string(s string) {
	w.buf = append(w.buf, s...)
	w.buf = append(w.buf, 0)
}

// flushTo writes the buffered messages to out and resets the buffer.
func (w *msgWriter) flushTo(out io.Writer) error {
	if len(w.buf) == 0 {
		return nil
	}
	_, err := out.Write(w.buf)
	w.buf = w.buf[:0]
	return err
}

// readStartup reads a startup-phase packet (no type byte).
func readStartup(r io.Reader) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := int(binary.BigEndian.Uint32(hdr[:]))
	if n < 8 || n > maxStartupLen {
		return nil, fatalErr(codeProtocolViolation, "invalid length of startup packet")
	}
	body := make([]byte, n-4)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, err
	}
	return body, nil
}

// readMessage reads a regular message: type byte, length, body.
func readMessage(r io.Reader) (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	typ := hdr[0]
	n := int64(binary.BigEndian.Uint32(hdr[1:]))
	limit := int64(maxLargeMsg)
	switch typ {
	case msgSync, msgFlush, msgTerminate, msgClose, msgDescribe, msgExecute, msgCopyDone:
		limit = maxSmallMsg
	}
	if n < 4 || n > limit {
		return 0, nil, fatalErr(codeProtocolViolation, "invalid message length")
	}
	n -= 4
	// Grow the buffer as data arrives rather than trusting the length.
	var buf bytes.Buffer
	if n < 1<<16 {
		buf.Grow(int(n))
	}
	if _, err := io.CopyN(&buf, r, n); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return 0, nil, err
	}
	return typ, buf.Bytes(), nil
}
