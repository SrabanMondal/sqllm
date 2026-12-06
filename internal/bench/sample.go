package bench

import (
	"math/rand"
	"sort"
	"strconv"
)

// Sample picks n questions spread across databases in proportion to how many
// questions each database has (largest-remainder rounding), with a fixed seed
// so every run with the same seed gets the same sample. The result is sorted
// by SortQuestions. n <= 0 or n >= len(qs) returns all questions.
func Sample(qs []Question, n int, seed int64) []Question {
	if n <= 0 || n >= len(qs) {
		out := append([]Question(nil), qs...)
		SortQuestions(out)
		return out
	}

	byDB := map[string][]Question{}
	for _, q := range qs {
		byDB[q.DBID] = append(byDB[q.DBID], q)
	}
	dbs := make([]string, 0, len(byDB))
	for db := range byDB {
		dbs = append(dbs, db)
	}
	sort.Strings(dbs)

	type share struct {
		db        string
		take      int
		remainder float64
	}
	shares := make([]share, 0, len(dbs))
	assigned := 0
	for _, db := range dbs {
		exact := float64(n) * float64(len(byDB[db])) / float64(len(qs))
		take := int(exact)
		shares = append(shares, share{db: db, take: take, remainder: exact - float64(take)})
		assigned += take
	}
	sort.SliceStable(shares, func(i, j int) bool { return shares[i].remainder > shares[j].remainder })
	for i := 0; assigned < n; i = (i + 1) % len(shares) {
		if shares[i].take < len(byDB[shares[i].db]) {
			shares[i].take++
			assigned++
		}
	}

	rng := rand.New(rand.NewSource(seed))
	var out []Question
	sort.Slice(shares, func(i, j int) bool { return shares[i].db < shares[j].db })
	for _, s := range shares {
		pool := append([]Question(nil), byDB[s.db]...)
		SortQuestions(pool)
		rng.Shuffle(len(pool), func(i, j int) { pool[i], pool[j] = pool[j], pool[i] })
		out = append(out, pool[:s.take]...)
	}
	SortQuestions(out)
	return out
}

// SortQuestions orders questions by database, then by ID. IDs that are both
// integers (BIRD) compare as numbers, so "9" sorts before "10"; other IDs
// come after them and compare as strings. The sampler depends on this order: changing it
// changes every seeded sample.
func SortQuestions(qs []Question) {
	sort.SliceStable(qs, func(i, j int) bool {
		if qs[i].DBID != qs[j].DBID {
			return qs[i].DBID < qs[j].DBID
		}
		return idLess(qs[i].ID, qs[j].ID)
	})
}

func idLess(a, b string) bool {
	x, errA := strconv.Atoi(a)
	y, errB := strconv.Atoi(b)
	switch {
	case errA == nil && errB == nil:
		return x < y
	case errA == nil:
		return true // integer IDs before others, so the order stays consistent
	case errB == nil:
		return false
	}
	return a < b
}
