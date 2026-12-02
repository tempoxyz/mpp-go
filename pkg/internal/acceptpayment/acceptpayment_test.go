package acceptpayment

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSplitHeaderList(t *testing.T) {
	tests := []struct {
		name    string
		header  string
		want    []string
		wantErr bool
	}{
		{
			name:   "simple list",
			header: "tempo/charge, stripe/charge",
			want:   []string{"tempo/charge", "stripe/charge"},
		},
		{
			name:   "quoted comma and semicolon",
			header: `tempo/charge;profile="a,b;c", stripe/charge`,
			want:   []string{`tempo/charge;profile="a,b;c"`, "stripe/charge"},
		},
		{
			name:   "escaped quote before comma",
			header: `tempo/charge;profile="a\",b", stripe/charge`,
			want:   []string{`tempo/charge;profile="a\",b"`, "stripe/charge"},
		},
		{name: "unterminated quote", header: `tempo/charge;profile="a,b`, wantErr: true},
		{name: "dangling quoted escape", header: `tempo/charge;profile="a\`, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := splitHeaderList(tt.header)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestRank(t *testing.T) {
	offers := [][2]string{{"conformance", "charge"}, {"tempo", "charge"}, {"stripe", "charge"}}
	offer := func(i int) (string, string) { return offers[i][0], offers[i][1] }
	tests := []struct {
		header string
		want   []int
	}{
		{"conformance/charge;q=0.5, tempo/charge", []int{1, 0}},
		{"tempo/charge, conformance/charge;q=0", []int{1}},
		{"*/charge;q=0.2, tempo/charge", []int{1, 0, 2}},
		{"tempo/*, tempo/charge;q=0", []int{}},
		{"solana/charge", []int{}},
	}
	for _, tt := range tests {
		t.Run(tt.header, func(t *testing.T) {
			entries, err := Parse(tt.header)
			require.NoError(t, err)
			assert.Equal(t, tt.want, Rank(len(offers), offer, entries))
		})
	}
}

func TestParseListBounds(t *testing.T) {
	tests := []struct {
		name, field string
		want        int
	}{
		{"empty elements", ", tempo/charge, , stripe/charge,", 2},
		{"only empty elements", ", ,", 0},
		{"at cap", strings.Repeat("tempo/charge,,", 63) + "tempo/charge,", 64},
		{"over cap", strings.Repeat("tempo/charge,", 65), 0},
		{"at byte cap", "tempo/charge;x=" + strings.Repeat("a", maxHeaderBytes-len("tempo/charge;x=")), 1},
		{"over byte cap", "tempo/charge;x=" + strings.Repeat("a", maxHeaderBytes), 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			entries, err := Parse(tt.field)
			if tt.want == 0 {
				require.Error(t, err)
				assert.Nil(t, entries)
				return
			}
			require.NoError(t, err)
			require.Len(t, entries, tt.want)
			for i, entry := range entries {
				assert.Equal(t, i, entry.Index)
			}
		})
	}
}
