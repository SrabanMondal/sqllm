package profile

import (
	"strconv"

	"github.com/SrabanMondal/text2sql/internal/db"
)

// Restrict returns col with its profile cut down to mode, so a profile made
// under a looser privacy mode never shows more than the current run allows.
// "" and samples-unmasked leave it unchanged.
func Restrict(col db.ColumnData, mode string) db.ColumnData {
	p := col.Profile
	if p == nil || mode == "" || mode == db.PrivacySamplesUnmasked {
		return col
	}
	cp := *p
	switch mode {
	case db.PrivacySchema:
		col.Profile = nil
		return col
	case db.PrivacyShape:
		cp.TopValues = nil
		if !numberOrISODate(cp.Min) || !numberOrISODate(cp.Max) {
			cp.Min, cp.Max = "", ""
		}
	default: // samples: mask personal-looking columns even if the scan did not
		personal := PersonalName(col.Name)
		for _, v := range cp.TopValues {
			if LooksPersonalValue(v.Value) {
				personal = true
			}
		}
		if personal {
			cp.Masked, cp.TopValues, cp.Min, cp.Max = true, nil, "", ""
		}
	}
	col.Profile = &cp
	return col
}

func numberOrISODate(s string) bool {
	if s == "" {
		return false
	}
	if _, err := strconv.ParseFloat(s, 64); err == nil {
		return true
	}
	return len(s) >= 10 && s[4] == '-' && s[7] == '-' && s[0] >= '0' && s[0] <= '9'
}
