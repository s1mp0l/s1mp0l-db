package session

import (
	"strconv"
	"strings"

	"github.com/s1mp0l/s1mp0l-db/internal/errs"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/ast"
	"github.com/s1mp0l/s1mp0l-db/internal/txn"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// param is a run-time setting (GUC).
type param struct {
	key      string // lower case
	name     string // display name
	def      string
	desc     string
	readOnly bool
	// norm validates and normalizes a new value.
	norm func(string) (string, bool)
}

func anyValue(v string) (string, bool) { return v, true }

func oneOf(vals ...string) func(string) (string, bool) {
	return func(v string) (string, bool) {
		for _, x := range vals {
			if strings.EqualFold(v, x) {
				return x, true
			}
		}
		return "", false
	}
}

func boolValue(v string) (string, bool) {
	switch strings.ToLower(v) {
	case "on", "true", "yes", "1", "t", "y":
		return "on", true
	case "off", "false", "no", "0", "f", "n":
		return "off", true
	}
	return "", false
}

func intValue(v string) (string, bool) {
	n, err := strconv.ParseInt(v, 10, 32)
	if err != nil || n < 0 {
		return "", false
	}
	return strconv.FormatInt(n, 10), true
}

var isoValue = oneOf("read committed", "repeatable read", "serializable", "read uncommitted")

// params are the supported settings, in SHOW ALL order.
var params = []*param{
	{key: "application_name", name: "application_name", desc: "Sets the application name to be reported in statistics and logs.", norm: anyValue},
	{key: "client_encoding", name: "client_encoding", def: "UTF8", desc: "Sets the client's character set encoding.",
		norm: func(v string) (string, bool) {
			switch strings.ToUpper(strings.ReplaceAll(v, "-", "")) {
			case "UTF8", "UNICODE":
				return "UTF8", true
			case "SQLASCII", "SQL_ASCII":
				return "SQL_ASCII", true
			}
			return "", false
		}},
	{key: "client_min_messages", name: "client_min_messages", def: "notice", desc: "Sets the message levels that are sent to the client.",
		norm: oneOf("debug5", "debug4", "debug3", "debug2", "debug1", "log", "notice", "warning", "error")},
	{key: "datestyle", name: "DateStyle", def: "ISO, MDY", desc: "Sets the display format for date and time values.",
		norm: func(v string) (string, bool) {
			if strings.Contains(strings.ToUpper(v), "ISO") || strings.EqualFold(v, "MDY") {
				return "ISO, MDY", true
			}
			return "", false
		}},
	{key: "default_transaction_isolation", name: "default_transaction_isolation", def: "read committed",
		desc: "Sets the transaction isolation level of each new transaction.", norm: isoValue},
	{key: "default_transaction_read_only", name: "default_transaction_read_only", def: "off",
		desc: "Sets the default read-only status of new transactions.", norm: boolValue},
	{key: "extra_float_digits", name: "extra_float_digits", def: "1", desc: "Sets the number of digits displayed for floating-point values.",
		norm: func(v string) (string, bool) {
			n, err := strconv.Atoi(v)
			if err != nil || n < -15 || n > 3 {
				return "", false
			}
			return v, true
		}},
	{key: "in_hot_standby", name: "in_hot_standby", def: "off", desc: "Shows whether hot standby is currently active.", readOnly: true},
	{key: "integer_datetimes", name: "integer_datetimes", def: "on", desc: "Shows whether datetimes are integer based.", readOnly: true},
	{key: "intervalstyle", name: "IntervalStyle", def: "postgres", desc: "Sets the display format for interval values.", norm: oneOf("postgres")},
	{key: "is_superuser", name: "is_superuser", def: "on", desc: "Shows whether the current user is a superuser.", readOnly: true},
	{key: "search_path", name: "search_path", def: `"$user", public`, desc: "Sets the schema search order for names that are not schema-qualified.", norm: anyValue},
	{key: "server_encoding", name: "server_encoding", def: "UTF8", desc: "Shows the server (database) character set encoding.", readOnly: true},
	{key: "server_version", name: "server_version", def: "16.0 (s1mp0l)", desc: "Shows the server version.", readOnly: true},
	{key: "server_version_num", name: "server_version_num", def: "160000", desc: "Shows the server version as an integer.", readOnly: true},
	{key: "session_authorization", name: "session_authorization", def: "postgres", desc: "Sets the session user name.", readOnly: true},
	{key: "standard_conforming_strings", name: "standard_conforming_strings", def: "on", desc: "Causes '...' strings to treat backslashes literally.",
		norm: oneOf("on")},
	{key: "statement_timeout", name: "statement_timeout", def: "0", desc: "Sets the maximum allowed duration of any statement (ms).", norm: intValue},
	{key: "timezone", name: "TimeZone", def: "UTC", desc: "Sets the time zone for displaying and interpreting time stamps.",
		norm: oneOf("UTC", "Etc/UTC", "GMT", "Z")},
	{key: "transaction_isolation", name: "transaction_isolation", desc: "Sets the current transaction's isolation level.", norm: isoValue},
	{key: "transaction_read_only", name: "transaction_read_only", desc: "Sets the current transaction's read-only status.", norm: boolValue},
}

func lookupParam(name string) *param {
	k := strings.ToLower(name)
	for _, p := range params {
		if p.key == k {
			return p
		}
	}
	return nil
}

func copyMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func isoName(l txn.IsolationLevel) string {
	switch l {
	case txn.RepeatableRead:
		return "repeatable read"
	case txn.Serializable:
		return "serializable"
	}
	return "read committed"
}

func parseIso(v string) txn.IsolationLevel {
	switch v {
	case "repeatable read":
		return txn.RepeatableRead
	case "serializable":
		return txn.Serializable
	}
	return txn.ReadCommitted
}

func (s *Session) defaultIsolation() txn.IsolationLevel {
	return parseIso(s.settings["default_transaction_isolation"])
}

func (s *Session) statementTimeout() int {
	n, _ := strconv.Atoi(s.settings["statement_timeout"])
	return n
}

// current returns the value of a setting.
func (s *Session) current(p *param) string {
	switch p.key {
	case "transaction_isolation":
		if s.block {
			return isoName(s.iso)
		}
		return isoName(s.defaultIsolation())
	case "transaction_read_only":
		if s.isReadOnly() {
			return "on"
		}
		return "off"
	}
	return s.settings[p.key]
}

func setValueText(st *ast.SetStmt) string {
	parts := make([]string, len(st.Values))
	for i, v := range st.Values {
		switch v := v.(type) {
		case *ast.StringLit:
			parts[i] = v.Value
		case *ast.IntegerLit:
			parts[i] = strconv.FormatInt(v.Value, 10)
		case *ast.NumericLit:
			parts[i] = v.Text
		default:
			parts[i] = ast.String(v)
		}
	}
	return strings.Join(parts, ", ")
}

func (s *Session) set(st *ast.SetStmt) (*Result, error) {
	p := lookupParam(st.Name)
	if p == nil {
		return nil, s.fail(errs.New(CodeUndefinedObject, "unrecognized configuration parameter \"%s\"", st.Name))
	}
	if p.readOnly {
		return nil, s.fail(errs.New(CodeCantChangeRuntimeParam, "parameter \"%s\" cannot be changed", p.name))
	}
	val := s.defaultOf(p)
	if !st.Default {
		v, ok := p.norm(setValueText(st))
		if !ok {
			return nil, s.fail(errs.New(CodeInvalidParameterValue, "invalid value for parameter \"%s\": \"%s\"", p.name, setValueText(st)))
		}
		val = v
	}
	switch p.key {
	case "transaction_isolation", "transaction_read_only":
		// SET transaction_isolation = x is SET TRANSACTION ISOLATION LEVEL x.
		var m ast.TransactionModes
		if p.key == "transaction_isolation" {
			if st.Default {
				val = s.settings["default_transaction_isolation"]
			}
			m.Isolation = map[string]ast.IsolationLevel{"read committed": ast.ReadCommitted, "read uncommitted": ast.ReadUncommitted,
				"repeatable read": ast.RepeatableRead, "serializable": ast.Serializable}[val]
		} else {
			if st.Default {
				val = s.settings["default_transaction_read_only"]
			}
			m.Access = ast.AccessReadWrite
			if val == "on" {
				m.Access = ast.AccessReadOnly
			}
		}
		return s.setTransaction(m)
	}
	if st.Local {
		if !s.inTxBlock() {
			s.warning(CodeNoActiveSQLTransaction, "SET LOCAL can only be used in transaction blocks")
			return tag("SET"), nil
		}
		if s.localSettings == nil {
			s.localSettings = map[string]string{}
		}
		if _, saved := s.localSettings[p.key]; !saved {
			s.localSettings[p.key] = s.settings[p.key]
		}
	} else if s.localSettings != nil {
		// A later SET overrides an earlier SET LOCAL.
		delete(s.localSettings, p.key)
	}
	s.settings[p.key] = val
	return tag("SET"), nil
}

func (s *Session) reset(st *ast.ResetStmt) (*Result, error) {
	if st.Name == "all" {
		for _, p := range params {
			if !p.readOnly && p.key != "transaction_isolation" && p.key != "transaction_read_only" {
				s.settings[p.key] = s.defaultOf(p)
			}
		}
		return tag("RESET"), nil
	}
	if _, err := s.set(&ast.SetStmt{Name: st.Name, Default: true}); err != nil {
		return nil, err
	}
	return tag("RESET"), nil
}

func textCol(name string) Column { return Column{Name: name, Type: types.Text, Typmod: types.NoTypmod} }

func (s *Session) show(st *ast.ShowStmt) (*Result, error) {
	if st.Name == "all" {
		res := &Result{Tag: "SHOW", Columns: []Column{textCol("name"), textCol("setting"), textCol("description")}}
		for _, p := range params {
			res.Rows = append(res.Rows, []types.Datum{types.NewText(p.name), types.NewText(s.current(p)), types.NewText(p.desc)})
		}
		return res, nil
	}
	p := lookupParam(st.Name)
	if p == nil {
		return nil, s.fail(errs.New(CodeUndefinedObject, "unrecognized configuration parameter \"%s\"", st.Name))
	}
	return &Result{Tag: "SHOW", Columns: []Column{textCol(p.name)}, Rows: [][]types.Datum{{types.NewText(s.current(p))}}}, nil
}

// defaultOf returns the value RESET restores: the startup-packet value
// (SetStartupOption) or the built-in default.
func (s *Session) defaultOf(p *param) string {
	if v, ok := s.defaults[p.key]; ok {
		return v
	}
	return p.def
}

// Setting returns the current value of a setting (as SHOW name shows it)
// and its display name, or ok == false if there is no such setting.
func (s *Session) Setting(name string) (value, displayName string, ok bool) {
	p := lookupParam(name)
	if p == nil {
		return "", "", false
	}
	return s.current(p), p.name, true
}

// SetStartupOption applies a setting from the connection's startup packet
// (or its "options" -c switches): like SET, but the value also becomes
// the session default that RESET restores. Unknown settings are 42704,
// read-only ones 55P02, invalid values 22023.
func (s *Session) SetStartupOption(name, value string) error {
	p := lookupParam(name)
	if p == nil {
		return errs.New(CodeUndefinedObject, "unrecognized configuration parameter \"%s\"", name)
	}
	if p.readOnly || p.key == "transaction_isolation" || p.key == "transaction_read_only" {
		return errs.New(CodeCantChangeRuntimeParam, "parameter \"%s\" cannot be changed now", p.name)
	}
	v, ok := p.norm(value)
	if !ok {
		return errs.New(CodeInvalidParameterValue, "invalid value for parameter \"%s\": \"%s\"", p.name, value)
	}
	if s.defaults == nil {
		s.defaults = map[string]string{}
	}
	s.defaults[p.key] = v
	s.settings[p.key] = v
	return nil
}

// SetUser records the session user name (session_authorization).
func (s *Session) SetUser(user string) { s.settings["session_authorization"] = user }
