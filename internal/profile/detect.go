package profile

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// personalExact are normalised column names (lower case, words joined by
// '_', camelCase split) that are personal on their own.
var personalExact = map[string]bool{
	"name_first": true, "name_last": true, "fname": true, "lname": true,
	"surname": true, "forename": true, "nickname": true,
	"dob": true, "birthday": true, "birthdate": true,
	"ssn": true, "sin": true, "nino": true, "passport": true, "iban": true,
	"ip": true, "ipaddr": true, "ipaddress": true, "ipv4": true, "ipv6": true,
	"address": true, "street": true, "addr": true,
	"phone": true, "mobile": true, "telephone": true, "tel": true, "fax": true, "cell": true,
	"email": true, "mail": true, "e_mail": true, "emailaddress": true,
	"password": true, "passwd": true, "pwd": true,
}

// personalSub are word sequences that make a column personal wherever they
// appear in the normalised name, e.g. "adm_email1", "home_phone_no",
// "customer_first_name", "date_of_birth".
var personalSub = []string{
	"email", "e_mail",
	"phone", "mobile", "telephone", "cellphone", "cell_phone", "fax_number", "fax_no",
	"first_name", "last_name", "full_name", "middle_name", "given_name", "family_name",
	"maiden_name", "firstname", "lastname", "fullname", "middlename", "surname", "forename",
	"f_name", "l_name",
	"address", "street", "addr_line", "address_line", "postal_address", "home_addr",
	"ssn", "social_security", "passport", "national_id", "nationalid", "national_insurance",
	"tax_id", "taxpayer_id", "driver_license", "drivers_license", "driving_licence", "licence_no", "license_no",
	"birth_date", "birthdate", "date_of_birth", "birthday", "dob",
	"ip_address", "ipaddress", "ip_addr",
	"card_number", "card_no", "card_num", "cardnumber", "credit_card", "creditcard", "cc_number", "ccnum",
	"iban", "account_number", "account_no", "account_num", "accountnumber", "acct_no", "acct_num", "bank_account",
	"password", "passwd",
}

// keySuffixes end names of keys and codes that only point at personal data
// ("address_id", "phone_id", "address_type_code"): they are not masked.
var keySuffixes = []string{"_id", "_key", "_code", "_type", "_description", "_count", "_flag", "_from", "_to"}

// idNames are identifiers that are personal in themselves, even ending in _id.
var idNames = []string{"ssn", "national_id", "nationalid", "tax_id", "taxpayer_id", "passport"}

// PersonalName reports whether a column name looks like personal data (the
// same rule profiling uses to mask a column).
func PersonalName(name string) bool { return personalName(name) }

// LooksPersonalValue reports whether one value looks like an email address or
// a phone number.
func LooksPersonalValue(s string) bool { return looksPersonal(s) }

// personalName reports whether a column name looks like personal data.
func personalName(name string) bool {
	n := normaliseName(name)
	if personalExact[n] {
		return true
	}
	for _, suf := range keySuffixes {
		if strings.HasSuffix(n, suf) {
			personalID := false
			for _, id := range idNames {
				if strings.Contains(n, id) {
					personalID = true
				}
			}
			if !personalID {
				return false
			}
			break
		}
	}
	padded := "_" + n + "_"
	for _, sub := range personalSub {
		// Match whole words, allowing a trailing digit (adm_email1).
		i := strings.Index(padded, "_"+sub)
		for i >= 0 {
			end := i + 1 + len(sub)
			if end < len(padded) {
				c := rune(padded[end])
				if c == '_' || unicode.IsDigit(c) {
					return true
				}
			}
			next := strings.Index(padded[i+1:], "_"+sub)
			if next < 0 {
				break
			}
			i += 1 + next
		}
	}
	return false
}

// normaliseName lower-cases a name and joins its words with '_':
// "AdmEmail1" -> "adm_email1", "First Name" -> "first_name".
func normaliseName(name string) string {
	var b strings.Builder
	rs := []rune(strings.TrimSpace(name))
	for i, r := range rs {
		switch {
		case unicode.IsUpper(r):
			if i > 0 && (unicode.IsLower(rs[i-1]) || (i+1 < len(rs) && unicode.IsLower(rs[i+1]) && unicode.IsUpper(rs[i-1]))) {
				b.WriteByte('_')
			}
			b.WriteRune(unicode.ToLower(r))
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := b.String()
	for strings.Contains(out, "__") {
		out = strings.ReplaceAll(out, "__", "_")
	}
	return strings.Trim(out, "_")
}

var (
	emailRe   = regexp.MustCompile(`^[^@\s]+@[^@\s]+\.[A-Za-z]{2,}$`)
	phoneRe   = regexp.MustCompile(`^\+?[\d\s\-().]{7,24}$`)
	zip4Re    = regexp.MustCompile(`^\d{5}-\d{4}$`)
	isoDateRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}([ T]\d{2}:\d{2}(:\d{2}(\.\d+)?)?(Z|[+-]\d{2}:?\d{2})?)?$`)
)

// isISODate reports whether s is an ISO-like date or timestamp, whose text
// order is its time order.
func isISODate(s string) bool {
	return isoDateRe.MatchString(strings.TrimSpace(s))
}

// looksPersonal reports whether one text value looks like an email address or
// a phone number. (IP addresses are left to column names: by value they
// cannot be told from version numbers such as 5.0.0.419.)
func looksPersonal(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) < 7 || len(s) > 254 {
		return false
	}
	if strings.Contains(s, "@") {
		return emailRe.MatchString(s)
	}
	if !phoneRe.MatchString(s) || isISODate(s) || zip4Re.MatchString(s) || strings.Count(s, ".") >= 2 {
		return false
	}
	if _, err := strconv.ParseFloat(s, 64); err == nil {
		return false // a plain number, not a phone number
	}
	digits := 0
	for _, r := range s {
		if unicode.IsDigit(r) {
			digits++
		}
	}
	// A phone number has 9+ digits and a leading + or separators.
	return digits >= 9 && digits <= 15 && (strings.HasPrefix(s, "+") || strings.ContainsAny(s, " -()"))
}
