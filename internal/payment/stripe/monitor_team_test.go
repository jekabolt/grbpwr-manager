package stripe

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/cache"
	mocks "github.com/jekabolt/grbpwr-manager/internal/dependency/mocks"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// TestStorefrontMonitorsCarryTheTeam: the storefront processor (env keys, New) runs its payment
// monitors as the team it was built for. In teams mode the store refuses a call with no team, so a
// monitor on a bare background ctx could never expire an unpaid order (stock held, order stuck).
// Both a monitor restarted at boot and one started for a new invoice must carry the team, and the
// monitor must still outlive the ctx it was started from.
func TestStorefrontMonitorsCarryTheTeam(t *testing.T) {
	team := tenant.Team{ID: 7, Slug: "shop7", DBName: "lk_shop7"}
	cache.SetDefaultCurrency("EUR")
	bootCtx, bootCancel := context.WithCancel(tenant.With(context.Background(), team))
	// Only the card method matters here; the missing order statuses error is expected.
	_ = cache.InitConsts(bootCtx, &entity.DictionaryInfo{
		PaymentMethods: []entity.PaymentMethod{{Id: 1, Name: entity.CARD, Allowed: true}},
	}, nil)

	expired := entity.Payment{PaymentInsert: entity.PaymentInsert{
		ExpiredAt: sql.NullTime{Time: time.Now().Add(-time.Minute), Valid: true},
	}}
	orders := mocks.NewMockOrder(t)
	repo := mocks.NewMockRepository(t)
	repo.EXPECT().Order().Return(orders).Maybe()
	orders.EXPECT().GetAwaitingPaymentsByPaymentType(mock.Anything, entity.CARD).
		Return([]entity.PaymentOrderUUID{{OrderUUID: "boot-order", Payment: expired}}, nil).Once()

	seen := make(chan tenant.Team, 2)
	done := &entity.Payment{PaymentInsert: entity.PaymentInsert{IsTransactionDone: true}}
	orders.EXPECT().GetPaymentByOrderUUID(mock.Anything, mock.Anything).
		RunAndReturn(func(ctx context.Context, _ string) (*entity.Payment, error) {
			got, _ := tenant.From(ctx)
			seen <- got
			return done, nil
		}).Times(2)

	inv, err := New(bootCtx, &Config{SecretKey: "sk_test_x", InvoiceExpiration: time.Minute}, repo, nil, entity.CARD)
	require.NoError(t, err)
	p := inv.(*Processor)
	t.Cleanup(func() { p.StopAllMonitors(context.Background()) })
	// The boot ctx ends (as Start's ctx would on a cancelled request); the monitors live on.
	bootCancel()

	// A new invoice's monitor, started from a request ctx that is already gone.
	reqCtx, reqCancel := context.WithCancel(tenant.With(context.Background(), team))
	reqCancel()
	p.StartMonitoringPayment(reqCtx, "new-order", expired)

	for i := 0; i < 2; i++ {
		select {
		case got := <-seen:
			require.Equal(t, team.ID, got.ID, "monitor ran without its team")
		case <-time.After(5 * time.Second):
			t.Fatal("monitor never ran")
		}
	}
}
