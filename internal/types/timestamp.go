package types

import "strings"

const (
	usecPerSec  int64 = 1_000_000
	usecPerDay  int64 = 86_400 * usecPerSec
	pgEpochDays int64 = 10957 // days from 1970-01-01 to 2000-01-01

	// minTimestamp is 4714-11-24 BC 00:00:00 (PostgreSQL MIN_TIMESTAMP).
	minTimestamp int64 = -211813488000000000
	// endTimestamp is 294277-01-01 00:00:00, exclusive (PostgreSQL
	// END_TIMESTAMP).
	endTimestamp int64 = 9223371331200000000
)

// daysFromCivil returns days since 1970-01-01 for a proleptic Gregorian date
// using astronomical year numbering (year 0 = 1 BC).
func daysFromCivil(y, m, d int64) int64 {
	if m <= 2 {
		y--
	}
	era := floorDiv(y, 400)
	yoe := y - era*400
	mp := (m + 9) % 12
	doy := (153*mp+2)/5 + d - 1
	doe := yoe*365 + yoe/4 - yoe/100 + doy
	return era*146097 + doe - 719468
}

// civilFromDays is the inverse of daysFromCivil.
func civilFromDays(z int64) (y, m, d int64) {
	z += 719468
	era := floorDiv(z, 146097)
	doe := z - era*146097
	yoe := (doe - doe/1460 + doe/36524 - doe/146096) / 365
	y = yoe + era*400
	doy := doe - (365*yoe + yoe/4 - yoe/100)
	mp := (5*doy + 2) / 153
	d = doy - (153*mp+2)/5 + 1
	if mp < 10 {
		m = mp + 3
	} else {
		m = mp - 9
	}
	if m <= 2 {
		y++
	}
	return
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		q--
	}
	return q
}

func isLeap(y int64) bool { return y%4 == 0 && (y%100 != 0 || y%400 == 0) }

func daysInMonth(y, m int64) int64 {
	switch m {
	case 2:
		if isLeap(y) {
			return 29
		}
		return 28
	case 4, 6, 9, 11:
		return 30
	}
	return 31
}

// appendTimestamp formats like PostgreSQL with DateStyle=ISO:
// "YYYY-MM-DD HH:MM:SS[.ffffff]" with trailing fractional zeros removed,
// years before 1 AD rendered with a " BC" suffix, and "infinity"/"-infinity"
// for the sentinels.
func appendTimestamp(dst []byte, ts int64) []byte {
	switch ts {
	case TimestampInfinity:
		return append(dst, "infinity"...)
	case TimestampNegInfinity:
		return append(dst, "-infinity"...)
	}
	days := floorDiv(ts, usecPerDay)
	tod := ts - days*usecPerDay
	y, mo, d := civilFromDays(days + pgEpochDays)
	bc := y <= 0
	if bc {
		y = 1 - y
	}
	dst = appendPadded(dst, y, 4)
	dst = append(dst, '-')
	dst = appendPadded(dst, mo, 2)
	dst = append(dst, '-')
	dst = appendPadded(dst, d, 2)
	dst = append(dst, ' ')
	sec := tod / usecPerSec
	frac := tod % usecPerSec
	dst = appendPadded(dst, sec/3600, 2)
	dst = append(dst, ':')
	dst = appendPadded(dst, sec/60%60, 2)
	dst = append(dst, ':')
	dst = appendPadded(dst, sec%60, 2)
	if frac != 0 {
		var buf [6]byte
		for i := 5; i >= 0; i-- {
			buf[i] = byte('0' + frac%10)
			frac /= 10
		}
		n := 6
		for buf[n-1] == '0' {
			n--
		}
		dst = append(dst, '.')
		dst = append(dst, buf[:n]...)
	}
	if bc {
		dst = append(dst, " BC"...)
	}
	return dst
}

func appendPadded(dst []byte, v int64, width int) []byte {
	var buf [20]byte
	i := len(buf)
	for v > 0 || len(buf)-i < width {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return append(dst, buf[i:]...)
}

// tsScanner is a tiny cursor over timestamp input.
type tsScanner struct {
	s string
	i int
}

func (p *tsScanner) digits(minN, maxN int) (int64, int, bool) {
	start := p.i
	var v int64
	for p.i < len(p.s) && p.i-start < maxN && p.s[p.i] >= '0' && p.s[p.i] <= '9' {
		v = v*10 + int64(p.s[p.i]-'0')
		p.i++
	}
	n := p.i - start
	return v, n, n >= minN
}

func (p *tsScanner) accept(c byte) bool {
	if p.i < len(p.s) && p.s[p.i] == c {
		p.i++
		return true
	}
	return false
}

// parseTimestamp parses a subset of PostgreSQL's timestamp input syntax:
//
//	[ws] YYYY-MM-DD [(' '|'T') HH:MM[:SS[.fraction]]] [zone] [' BC'|' AD'] [ws]
//
// plus the special values "infinity", "+infinity", "-infinity" and "epoch"
// (case-insensitive). The year has 4 to 6 digits. A time zone suffix ("Z",
// "UTC", "GMT" or a numeric offset like +05, -0330, +05:30) is accepted and
// ignored, exactly as PostgreSQL ignores it for timestamp without time zone.
// Fractions beyond microseconds are rounded half up; 24:00:00 and leap
// second 60 are accepted and roll over, as in PostgreSQL.
func parseTimestamp(in string) (int64, error) {
	s := trimSpace(in)
	switch strings.ToLower(s) {
	case "infinity", "+infinity":
		return TimestampInfinity, nil
	case "-infinity":
		return TimestampNegInfinity, nil
	case "epoch":
		return -pgEpochDays * usecPerDay, nil
	}
	p := tsScanner{s: s}
	bad := func() (int64, error) { return 0, errSyntax(Timestamp, in) }
	rangeErr := func() (int64, error) {
		return 0, errorf(CodeDatetimeFieldOverflow, "date/time field value out of range: \"%s\"", in)
	}

	year, _, ok := p.digits(4, 6)
	if !ok || !p.accept('-') {
		return bad()
	}
	month, _, ok := p.digits(1, 2)
	if !ok || !p.accept('-') {
		return bad()
	}
	day, _, ok := p.digits(1, 2)
	if !ok {
		return bad()
	}
	var hour, minute, sec, usec int64
	if p.i < len(s) && (s[p.i] == ' ' || s[p.i] == 'T' || s[p.i] == 't') &&
		p.i+1 < len(s) && s[p.i+1] >= '0' && s[p.i+1] <= '9' {
		p.i++
		if hour, _, ok = p.digits(1, 2); !ok || !p.accept(':') {
			return bad()
		}
		if minute, _, ok = p.digits(2, 2); !ok {
			return bad()
		}
		if p.accept(':') {
			if sec, _, ok = p.digits(2, 2); !ok {
				return bad()
			}
			if p.accept('.') {
				start := p.i
				var frac int64
				nd := 0
				for p.i < len(s) && s[p.i] >= '0' && s[p.i] <= '9' {
					if nd < 6 {
						frac = frac*10 + int64(s[p.i]-'0')
					} else if nd == 6 && s[p.i] >= '5' {
						frac++ // round half up on the 7th digit
					}
					nd++
					p.i++
				}
				if p.i == start {
					return bad()
				}
				for k := nd; k < 6; k++ {
					frac *= 10
				}
				usec = frac
			}
		}
	}
	// Optional zone, ignored for timestamp without time zone.
	rest := s[p.i:]
	yearBC := false
	if rest != "" {
		r := strings.TrimLeft(rest, " ")
		bc := false
		lower := strings.ToLower(r)
		switch {
		case strings.HasSuffix(lower, " bc") || lower == "bc":
			bc = true
			r = strings.TrimRight(r[:len(r)-2], " ")
		case strings.HasSuffix(lower, " ad") || lower == "ad":
			r = strings.TrimRight(r[:len(r)-2], " ")
		}
		if !validZone(r) {
			return bad()
		}
		if bc {
			yearBC = true
		}
	}
	if year == 0 {
		return rangeErr() // there is no year 0 in AD/BC numbering
	}
	if yearBC {
		year = 1 - year // astronomical numbering: 1 BC is year 0
	}
	if month < 1 || month > 12 || day < 1 || day > daysInMonth(year, month) {
		return rangeErr()
	}
	if hour > 24 || minute > 59 || sec > 60 ||
		(hour == 24 && (minute != 0 || sec != 0 || usec != 0)) {
		return rangeErr()
	}
	days := daysFromCivil(year, month, day) - pgEpochDays
	// Bound the day count before multiplying so the arithmetic cannot
	// overflow; the precise range check follows.
	if days < minTimestamp/usecPerDay-1 || days > endTimestamp/usecPerDay+1 {
		return 0, errorf(CodeDatetimeFieldOverflow, "timestamp out of range: \"%s\"", in)
	}
	ts := days*usecPerDay + ((hour*60+minute)*60+sec)*usecPerSec + usec
	if ts < minTimestamp || ts >= endTimestamp {
		return 0, errorf(CodeDatetimeFieldOverflow, "timestamp out of range: \"%s\"", in)
	}
	return ts, nil
}

func validZone(z string) bool {
	switch strings.ToLower(z) {
	case "", "z", "utc", "gmt":
		return true
	}
	if z[0] != '+' && z[0] != '-' {
		return false
	}
	p := tsScanner{s: z, i: 1}
	h, n, ok := p.digits(1, 4)
	if !ok {
		return false
	}
	if n <= 2 && p.accept(':') {
		if _, _, ok := p.digits(2, 2); !ok {
			return false
		}
	} else if n == 3 || (n == 4 && h%100 > 59) {
		return false
	}
	return p.i == len(z)
}
