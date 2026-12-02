package pgwire

import (
	"crypto/hmac"
	"crypto/md5"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"
)

// AuthMethod is a client authentication method (pg_hba.conf's method).
type AuthMethod string

// Authentication methods.
const (
	// AuthTrust accepts every user without a password.
	AuthTrust AuthMethod = "trust"
	// AuthPassword asks for the password in clear text.
	AuthPassword AuthMethod = "password"
	// AuthMD5 uses PostgreSQL's salted MD5 challenge.
	AuthMD5 AuthMethod = "md5"
	// AuthSCRAM uses SCRAM-SHA-256 (RFC 5802/7677), without channel
	// binding.
	AuthSCRAM AuthMethod = "scram-sha-256"
)

// Authentication request codes (AuthenticationXXX messages).
const (
	authOK           = 0
	authCleartext    = 3
	authMD5          = 5
	authSASL         = 10
	authSASLContinue = 11
	authSASLFinal    = 12
)

const scramIterations = 4096

func (c *conn) authFailed() error {
	return fatalErr(codeInvalidPassword, "password authentication failed for user \"%s\"", c.user)
}

// authenticate runs the configured authentication exchange.
func (c *conn) authenticate() error {
	method := c.srv.cfg.Auth
	if method == "" || method == AuthTrust {
		return nil
	}
	password, known := c.srv.cfg.Users[c.user]
	switch method {
	case AuthPassword:
		c.sendAuth(authCleartext, nil)
		body, err := c.readPassword()
		if err != nil {
			return err
		}
		r := &msgReader{b: body}
		got := r.string()
		if err := r.end(); err != nil {
			return err
		}
		if !known || subtle.ConstantTimeCompare([]byte(got), []byte(password)) != 1 {
			return c.authFailed()
		}
		return nil
	case AuthMD5:
		var salt [4]byte
		_, _ = rand.Read(salt[:])
		c.sendAuth(authMD5, salt[:])
		body, err := c.readPassword()
		if err != nil {
			return err
		}
		r := &msgReader{b: body}
		got := r.string()
		if err := r.end(); err != nil {
			return err
		}
		if !known || subtle.ConstantTimeCompare([]byte(got), []byte(md5Password(c.user, password, salt[:]))) != 1 {
			return c.authFailed()
		}
		return nil
	case AuthSCRAM:
		return c.scram(password, known)
	}
	return fatalErr(codeInvalidAuthorization, "unsupported authentication method %q", method)
}

// md5Password returns the response PostgreSQL expects for MD5 auth:
// "md5" || md5hex(md5hex(password || user) || salt).
func md5Password(user, password string, salt []byte) string {
	inner := md5.Sum([]byte(password + user))
	h := md5.New()
	h.Write([]byte(hex.EncodeToString(inner[:])))
	h.Write(salt)
	return "md5" + hex.EncodeToString(h.Sum(nil))
}

func (c *conn) sendAuth(code int32, data []byte) {
	c.out.begin('R')
	c.out.int32(code)
	c.out.buf = append(c.out.buf, data...)
	c.out.finish()
}

// readPassword flushes pending output and reads a PasswordMessage-type
// ('p') message.
func (c *conn) readPassword() ([]byte, error) {
	if err := c.flush(); err != nil {
		return nil, err
	}
	typ, body, err := readMessage(c.rd)
	if err != nil {
		return nil, err
	}
	if typ != msgPassword {
		return nil, fatalErr(codeProtocolViolation, "expected password response, got message type %d", typ)
	}
	return body, nil
}

func hmacSHA256(key []byte, msg string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(msg))
	return h.Sum(nil)
}

// scram runs a SCRAM-SHA-256 exchange. The server-side secret is derived
// from the configured clear-text password with a per-exchange salt.
func (c *conn) scram(password string, known bool) error {
	c.sendAuth(authSASL, []byte("SCRAM-SHA-256\x00\x00"))
	body, err := c.readPassword()
	if err != nil {
		return err
	}
	r := &msgReader{b: body}
	mech := r.string()
	n := int(r.int32())
	clientFirst := string(r.bytes(n))
	if err := r.end(); err != nil {
		return err
	}
	if mech != "SCRAM-SHA-256" {
		return fatalErr(codeProtocolViolation, "client selected an invalid SASL authentication mechanism")
	}
	// gs2-header: "n,," (no channel binding) or "y,," (client supports it
	// but thinks the server does not).
	if !strings.HasPrefix(clientFirst, "n,,") && !strings.HasPrefix(clientFirst, "y,,") {
		return fatalErr(codeProtocolViolation, "malformed SCRAM message (unsupported channel binding)")
	}
	clientFirstBare := clientFirst[3:]
	var clientNonce string
	for _, attr := range strings.Split(clientFirstBare, ",") {
		if strings.HasPrefix(attr, "r=") {
			clientNonce = attr[2:]
		}
	}
	if clientNonce == "" {
		return fatalErr(codeProtocolViolation, "malformed SCRAM message (missing nonce)")
	}
	var nonceBytes [18]byte
	var salt [16]byte
	_, _ = rand.Read(nonceBytes[:])
	_, _ = rand.Read(salt[:])
	nonce := clientNonce + base64.StdEncoding.EncodeToString(nonceBytes[:])
	serverFirst := fmt.Sprintf("r=%s,s=%s,i=%d", nonce, base64.StdEncoding.EncodeToString(salt[:]), scramIterations)
	c.sendAuth(authSASLContinue, []byte(serverFirst))

	body, err = c.readPassword()
	if err != nil {
		return err
	}
	clientFinal := string(body)
	i := strings.LastIndex(clientFinal, ",p=")
	if i < 0 {
		return fatalErr(codeProtocolViolation, "malformed SCRAM message (missing proof)")
	}
	withoutProof := clientFinal[:i]
	proof, err := base64.StdEncoding.DecodeString(clientFinal[i+3:])
	if err != nil || len(proof) != sha256.Size {
		return fatalErr(codeProtocolViolation, "malformed SCRAM message (invalid proof)")
	}
	var gotNonce, cbind string
	for _, attr := range strings.Split(withoutProof, ",") {
		switch {
		case strings.HasPrefix(attr, "r="):
			gotNonce = attr[2:]
		case strings.HasPrefix(attr, "c="):
			cbind = attr[2:]
		}
	}
	if gotNonce != nonce {
		return fatalErr(codeProtocolViolation, "invalid SCRAM response (nonce mismatch)")
	}
	if cbind != base64.StdEncoding.EncodeToString([]byte(clientFirst[:3])) {
		return fatalErr(codeProtocolViolation, "invalid SCRAM response (channel binding mismatch)")
	}
	salted, err := pbkdf2.Key(sha256.New, password, salt[:], scramIterations, sha256.Size)
	if err != nil {
		return err
	}
	clientKey := hmacSHA256(salted, "Client Key")
	storedKey := sha256.Sum256(clientKey)
	authMessage := clientFirstBare + "," + serverFirst + "," + withoutProof
	clientSig := hmacSHA256(storedKey[:], authMessage)
	recovered := make([]byte, len(proof))
	for i := range proof {
		recovered[i] = proof[i] ^ clientSig[i]
	}
	check := sha256.Sum256(recovered)
	if !known || subtle.ConstantTimeCompare(check[:], storedKey[:]) != 1 {
		return c.authFailed()
	}
	serverKey := hmacSHA256(salted, "Server Key")
	serverSig := hmacSHA256(serverKey, authMessage)
	c.sendAuth(authSASLFinal, []byte("v="+base64.StdEncoding.EncodeToString(serverSig)))
	return nil
}
