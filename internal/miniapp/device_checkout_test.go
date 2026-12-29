package miniapp

import (
	"context"
	"testing"
	"time"

	"link-bot/internal/database"
	"link-bot/internal/payment"
	"link-bot/internal/runtimeconfig"
)

func TestDeviceCheckoutPrice(t *testing.T) {
	now := time.Date(2026, 12, 29, 8, 14, 0, 0, time.UTC)
	pack := runtimeconfig.DevicePackSettings{Devices: 10, PriceRub: 300, PriceStars: 204}
	for _, tc := range []struct {
		name                         string
		plan                         checkoutPlan
		remaining, month, rub, stars int
	}{
		{"first week", checkoutPlan{Days: 7}, 0, 30, 70, 48},
		{"renewal", checkoutPlan{Days: 7}, 3, 30, 100, 68},
		{"custom month", checkoutPlan{Months: 1}, 0, 31, 310, 211},
		{"two months", checkoutPlan{Months: 2}, 0, 30, 600, 408},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := now.Add(time.Duration(tc.remaining) * 24 * time.Hour)
			end := devicePackPlanEnd(start, tc.plan, tc.month)
			for kind, want := range map[database.InvoiceType]int{
				database.InvoiceTypeBalance: tc.rub, database.InvoiceTypeP2P: tc.rub, database.InvoiceTypeTelegram: tc.stars,
			} {
				if got := checkoutDevicePrice(pack, kind, &end, now); got != want {
					t.Errorf("%s: got %d, want %d", kind, got, want)
				}
			}
		})
	}
}

func TestExtraDevicesRequirePaidInvoiceAndFutureExpiry(t *testing.T) {
	future := time.Now().Add(time.Hour)
	past := time.Now().Add(-time.Hour)
	for _, tc := range []struct {
		kind   database.InvoiceType
		amount float64
		expiry *time.Time
	}{
		{database.InvoiceTypeBalance, 0, &future},
		{database.InvoiceTypeTelegram, 100, nil},
		{database.InvoiceTypeP2P, 100, &past},
		{database.InvoiceTypeFree, 100, &future},
	} {
		options := payment.CreatePurchaseOptions{ExtraDevices: 10, DeviceExpiresAt: tc.expiry}
		_, id, err := (payment.PaymentService{}).CreatePurchaseWithOptions(context.Background(), tc.amount, 1, &database.Customer{}, tc.kind, options)
		if err == nil || id != 0 {
			t.Errorf("accepted invalid device order: %+v", tc)
		}
	}
}
