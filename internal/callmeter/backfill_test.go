package callmeter

import (
	"context"
	"slices"
	"testing"
	"time"
)

// TestWriteBatchesEndsAWriteByItsRowsAndItsTime: a write ends at 500 rows or
// once its time is up, whichever comes first, always takes one row, and every
// row is written once.
func TestWriteBatchesEndsAWriteByItsRowsAndItsTime(t *testing.T) {
	saved := ShortWrite
	t.Cleanup(func() { ShortWrite = saved })
	for _, tc := range []struct {
		name  string
		limit time.Duration
		rows  int
		want  []int // rows of each write
	}{
		{"no row", time.Hour, 0, nil},
		{"a full write", time.Hour, 500, []int{500}},
		{"a row more", time.Hour, 501, []int{500, 1}},
		{"no time", 0, 3, []int{1, 1, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ShortWrite = tc.limit
			var got, seen []int
			rows := make([]int, tc.rows)
			for i := range rows {
				rows[i] = i
			}
			written := 0
			b := &Backfiller{Store: openTestStore(t), Pause: func() {
				got = append(got, len(seen)-written)
				written = len(seen)
			}}
			changed, also, err := WriteBatches(context.Background(), b.Write, rows, func(_ *Tx, row int) (int64, int64, error) {
				seen = append(seen, row)
				return 1, 2, nil
			})
			if err != nil || changed != int64(tc.rows) || also != int64(2*tc.rows) || !slices.Equal(got, tc.want) || !slices.Equal(seen, rows) {
				t.Errorf("WriteBatches = %d, %d, %v; writes of %v rows, want %v, each row once", changed, also, err, got, tc.want)
			}
		})
	}
}
