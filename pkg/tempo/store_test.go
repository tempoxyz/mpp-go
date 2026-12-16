package tempo

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/tempoxyz/mpp-go/pkg/store"
)

// The Tempo names stay aliases of package store's, so existing code keeps
// working.
var (
	_ store.Store         = Store(nil)
	_ store.ExpiringStore = ExpiringStore(nil)
	_ store.AtomicStore   = AtomicStore(nil)
	_ *store.MemoryStore  = (*MemoryStore)(nil)
	_ ExpiringStore       = NewMemoryStore()
	_ AtomicStore         = NewMemoryStore()
)

func TestStoreKeys(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		got  string
		want string
	}{
		{
			name: "charge key lowercases hash",
			got:  ChargeStoreKey("0xABC123"),
			want: "mppx:charge:0xabc123",
		},
		{
			name: "charge key prefixes unprefixed hash",
			got:  ChargeStoreKey("ABC123"),
			want: "mppx:charge:0xabc123",
		},
		{
			name: "proof key prefixes challenge id",
			got:  ChargeProofStoreKey("challenge-1"),
			want: "mppx:charge:proof:challenge-1",
		},
		{
			name: "sponsored key lowercases transaction hash",
			got:  ChargeSponsoredTransactionStoreKey("0xABC123"),
			want: "mppx:charge:sponsor:0xabc123",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if !assert.Equalf(t, tt.want, tt.got,
				"key = %q, want %q", tt.got, tt.want) {
				return
			}

		})
	}
}
