package read

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// dateKind says what a number format shows of a number that counts days.
type dateKind int

const (
	notDate dateKind = iota
	day
	clock
	dayClock
	duration
)

// builtInKind is the kind of a number format that a workbook names by number and does not spell out (ECMA-376, part 1, 18.8.30).
func builtInKind(id int) dateKind {
	switch {
	case id >= 14 && id <= 17, id >= 27 && id <= 36, id >= 50 && id <= 58:
		return day
	case id >= 18 && id <= 21, id == 45, id == 47:
		return clock
	case id == 22:
		return dayClock
	case id == 46:
		return duration
	}
	return notDate
}

// formatKind is the kind of a number format that is spelt out. Its first section counts; text in quotes, after a backslash and in
// brackets says nothing, but "[h]", which counts hours past a day.
func formatKind(code string) dateKind {
	var date, hours bool
	var month bool
	for i := 0; i < len(code); i++ {
		switch c := code[i]; c {
		case ';':
			i = len(code)
		case '"':
			i = closingQuote(code, i)
		case '\\', '_', '*':
			i++
		case '[':
			end := strings.IndexByte(code[i:], ']')
			if end < 0 {
				return notDate
			}
			switch strings.ToLower(code[i+1 : i+end]) {
			case "h", "hh", "m", "mm", "s", "ss":
				return duration
			}
			i += end
		case 'y', 'Y', 'd', 'D':
			date = true
		case 'h', 'H', 's', 'S':
			hours = true
		case 'm', 'M':
			month = true
		}
	}
	switch {
	case date && hours:
		return dayClock
	case date:
		return day
	case hours:
		return clock
	case month:
		return day
	}
	return notDate
}

// lastDay is 31 December 9999, the last day a spreadsheet has.
const lastDay = 2_958_465

// showDate writes a number of days as the date it is shown as, in the order of ISO 8601 whatever the format of the file.
func showDate(v string, kind dateKind, from1904 bool) (string, bool) {
	n, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err != nil || math.IsNaN(n) || n < 0 || n > lastDay {
		return "", false
	}
	days := int(n)
	seconds := int(math.Round((n - float64(days)) * 86400))
	if seconds == 86400 {
		days, seconds = days+1, 0
	}
	hms := fmt.Sprintf("%02d:%02d:%02d", seconds/3600, seconds/60%60, seconds%60)
	if kind == duration {
		return fmt.Sprintf("%d:%02d:%02d", days*24+seconds/3600, seconds/60%60, seconds%60), true
	}
	if kind == clock && days == 0 {
		return hms, true
	}
	base := time.Date(1899, time.December, 30, 0, 0, 0, 0, time.UTC)
	switch {
	case from1904:
		base = time.Date(1904, time.January, 1, 0, 0, 0, 0, time.UTC)
	case days < 60:
		// The calendar of spreadsheets has a 29 February 1900, which never was.
		days++
	}
	date := base.AddDate(0, 0, days).Format(time.DateOnly)
	if seconds != 0 || kind == dayClock {
		return date + " " + hms, true
	}
	return date, true
}

// closingQuote is the index of the quote that closes the one at i, or the length of s where none does.
func closingQuote(s string, i int) int {
	if n := strings.IndexByte(s[i+1:], '"'); n >= 0 {
		return i + 1 + n
	}
	return len(s)
}
