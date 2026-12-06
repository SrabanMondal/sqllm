package db

// Privacy modes decide how much real data a column profile may hold, and so
// how much of it can reach a model.
const (
	// PrivacySamples (default): counts, ranges, and a few real values; columns
	// that look personal (email, phone, name, address, id numbers) are masked.
	PrivacySamples = "samples"
	// PrivacyShape: counts and numeric/date ranges only, no real text values.
	PrivacyShape = "shape"
	// PrivacySchema: no profile at all (names and types only).
	PrivacySchema = "schema"
	// PrivacySamplesUnmasked: like samples but nothing is masked. Only for
	// public data such as benchmarks; never the default.
	PrivacySamplesUnmasked = "samples-unmasked"
)

// ShowsValues reports whether a privacy mode keeps real values in profiles.
func ShowsValues(mode string) bool {
	return mode == PrivacySamples || mode == PrivacySamplesUnmasked
}

// ValueCount is one frequent value and how often it appeared in the sample.
type ValueCount struct {
	Value string
	Count int64
}

// ColumnProfile describes what a column's data looks like, computed at scan
// time from a bounded sample of rows. It is the contract between profiling
// (which fills it) and prompt rendering (which shows it to the model).
type ColumnProfile struct {
	Privacy        string  // mode used when this profile was computed
	SampledRows    int64   // rows looked at
	TableRows      int64   // total rows in the table (-1 if not counted)
	NullFraction   float64 // share of sampled rows that are NULL
	EmptyFraction  float64 // share of sampled rows that are '' (text columns)
	DistinctCount  int64   // distinct non-NULL values in the sample
	DistinctCapped bool    // true when DistinctCount hit the counting cap
	Min, Max       string  // smallest/largest value; numbers and dates only in shape mode
	TopValues      []ValueCount
	Masked         bool // personal-looking column: real values withheld
}
