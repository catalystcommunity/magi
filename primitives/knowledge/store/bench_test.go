//go:build knowledgebench

package store

import (
	"fmt"
	"testing"
)

// TestSearchBenchmark prints the p50 and the p95 of each kind of query at
// 10 times the data of the development installation. Run it with a
// database:
//
//	tools/test-db.sh -- sh -c 'cd primitives/knowledge && GOWORK=off go test -count=1 -tags knowledgebench -run TestSearchBenchmark -v ./store'
func TestSearchBenchmark(t *testing.T) {
	d := seedSpeed(t, testDB(t))
	var n [2]int
	d.st.DB.QueryRow(ctx, `SELECT (SELECT count(*) FROM entities), (SELECT count(*) FROM claims)`).Scan(&n[0], &n[1])
	fmt.Printf("%d entities, %d claims\n\n", n[0], n[1])
	fmt.Println("| Call | Access | p50 (ms) | p95 (ms) |")
	fmt.Println("| --- | --- | --- | --- |")
	for _, r := range measureSpeed(t, d, 30, nil) {
		fmt.Printf("| %s | %s | %.1f | %.1f |\n", r.kind, r.access, ms(r.p50), ms(r.p95))
	}
}
