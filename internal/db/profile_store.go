package db

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// ParsePrivacy normalises a privacy mode name. "" means the default,
// PrivacySamples.
func ParsePrivacy(s string) (string, error) {
	switch m := strings.ToLower(strings.TrimSpace(s)); m {
	case "":
		return PrivacySamples, nil
	case PrivacySamples, PrivacyShape, PrivacySchema, PrivacySamplesUnmasked:
		return m, nil
	default:
		return "", fmt.Errorf("unknown privacy mode %q (use samples, shape, schema, or samples-unmasked for public data)", s)
	}
}

// TableProfiles is the profiling result of one table: the privacy mode used
// and one profile per column name (nil or missing = no profile, as in schema
// mode or when that column could not be read).
type TableProfiles struct {
	Table   string
	Privacy string
	Columns map[string]*ColumnProfile
}

// storedProfile is the JSON form of a ColumnProfile in the columns.profile
// column. Short keys keep large stores small.
type storedProfile struct {
	Privacy        string       `json:"p,omitempty"`
	SampledRows    int64        `json:"s"`
	TableRows      int64        `json:"r"`
	NullFraction   float64      `json:"n,omitempty"`
	EmptyFraction  float64      `json:"e,omitempty"`
	DistinctCount  int64        `json:"d"`
	DistinctCapped bool         `json:"dc,omitempty"`
	Min            string       `json:"lo,omitempty"`
	Max            string       `json:"hi,omitempty"`
	TopValues      []storedTopV `json:"t,omitempty"`
	Masked         bool         `json:"m,omitempty"`
}

type storedTopV struct {
	V string `json:"v"`
	C int64  `json:"c"`
}

func encodeProfile(p *ColumnProfile) (any, error) {
	if p == nil {
		return nil, nil
	}
	sp := storedProfile{
		Privacy: p.Privacy, SampledRows: p.SampledRows, TableRows: p.TableRows,
		NullFraction: p.NullFraction, EmptyFraction: p.EmptyFraction,
		DistinctCount: p.DistinctCount, DistinctCapped: p.DistinctCapped,
		Min: p.Min, Max: p.Max, Masked: p.Masked,
	}
	for _, v := range p.TopValues {
		sp.TopValues = append(sp.TopValues, storedTopV{V: v.Value, C: v.Count})
	}
	b, err := json.Marshal(sp)
	if err != nil {
		return nil, err
	}
	return string(b), nil
}

func decodeProfile(s string) (*ColumnProfile, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	var sp storedProfile
	if err := json.Unmarshal([]byte(s), &sp); err != nil {
		return nil, err
	}
	p := &ColumnProfile{
		Privacy: sp.Privacy, SampledRows: sp.SampledRows, TableRows: sp.TableRows,
		NullFraction: sp.NullFraction, EmptyFraction: sp.EmptyFraction,
		DistinctCount: sp.DistinctCount, DistinctCapped: sp.DistinctCapped,
		Min: sp.Min, Max: sp.Max, Masked: sp.Masked,
	}
	for _, v := range sp.TopValues {
		p.TopValues = append(p.TopValues, ValueCount{Value: v.V, Count: v.C})
	}
	return p, nil
}

// SaveProfiles stores column profiles and the privacy mode they were made
// with, for many tables in one transaction. Columns not named in a table's
// map get their profile cleared. Tables missing from the store are skipped.
func (s *SQLiteStore) SaveProfiles(profiles []TableProfiles) error {
	if len(profiles) == 0 {
		return nil
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	clearStmt, err := tx.Prepare("UPDATE columns SET profile = NULL WHERE table_id = ?")
	if err != nil {
		return err
	}
	defer clearStmt.Close()
	colStmt, err := tx.Prepare("UPDATE columns SET profile = ? WHERE table_id = ? AND name = ?")
	if err != nil {
		return err
	}
	defer colStmt.Close()
	tblStmt, err := tx.Prepare("UPDATE tables SET profile_privacy = ? WHERE id = ?")
	if err != nil {
		return err
	}
	defer tblStmt.Close()

	for _, tp := range profiles {
		var id int64
		err := tx.QueryRow("SELECT id FROM tables WHERE name = ?", tp.Table).Scan(&id)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return err
		}
		if _, err := clearStmt.Exec(id); err != nil {
			return err
		}
		for col, p := range tp.Columns {
			if p == nil {
				continue
			}
			enc, err := encodeProfile(p)
			if err != nil {
				return fmt.Errorf("encode profile %s.%s: %w", tp.Table, col, err)
			}
			if _, err := colStmt.Exec(enc, id, col); err != nil {
				return err
			}
		}
		if _, err := tblStmt.Exec(tp.Privacy, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ProfilePrivacies returns, for every stored table, the privacy mode its
// profiles were made with ("" = never profiled, or changed since).
func (s *SQLiteStore) ProfilePrivacies() (map[string]string, error) {
	rows, err := s.DB.Query("SELECT name, COALESCE(profile_privacy, '') FROM tables")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var name, mode string
		if err := rows.Scan(&name, &mode); err != nil {
			return nil, err
		}
		out[name] = mode
	}
	return out, rows.Err()
}

// TablesNeedingProfiles returns the names of stored tables whose profiles are
// missing or were made with a different privacy mode.
func (s *SQLiteStore) TablesNeedingProfiles(privacy string) ([]string, error) {
	modes, err := s.ProfilePrivacies()
	if err != nil {
		return nil, err
	}
	var out []string
	for name, mode := range modes {
		if mode != privacy {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out, nil
}
