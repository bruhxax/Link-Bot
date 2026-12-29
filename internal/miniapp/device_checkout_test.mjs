import assert from "node:assert/strict";
import fs from "node:fs";
import test from "node:test";
import vm from "node:vm";

const source = fs.readFileSync(new URL("./static/app.js", import.meta.url), "utf8");
const pricing = source.slice(source.indexOf("function getDevicePacks("), source.indexOf("function openDevicePackPaymentMethods("));
const pack = { id: "ten", devices: 10, priceRub: 300, priceStars: 204 };
const now = Date.UTC(2026, 11, 29, 8, 14);
const day = 86400000;

function checkout(remainingDays, method = "rub") {
  const plan = { priceRub: 200, priceStars: 136, deviceLimitCount: 1, days: 7 };
  const subscription = {
    expiresAt: remainingDays == null ? null : new Date(now + remainingDays * day).toISOString(),
    deviceLimitCount: 1,
  };
  const state = { data: { subscription, meta: { daysInMonth: 31 } }, devicePackDraftId: pack.id, locale: "ru" };
  const context = vm.createContext({
    state, Date: class extends Date { static now() { return now; } },
    getRuntimeSettings: () => ({ devicePacks: [pack] }),
    getSelectedPlan: () => plan, getSelectedPaymentMethod: () => ({ id: method }),
    isSubscriptionActive: () => remainingDays > 0,
    formatCurrency: value => value + " ₽", formatNumber: String, formatShortDateLabel: String,
    escapeHtml: String, escapeAttribute: String, localizedText: value => value,
    getActivePromo: () => null, getSelectedTrafficPack: () => null, trafficPackPrice: () => 0,
    icon: () => "", modalStateClass: () => "",
  });
  vm.runInContext(pricing, context);
  return { context, plan, state };
}

test("first purchase and expired access quote the purchased week in both currencies", () => {
  for (const remaining of [null, -2]) {
    for (const method of ["rub", "stars"]) {
      const { context: c, plan } = checkout(remaining, method);
      const html = c.renderDevicePackModal();
      assert.match(html, /2027-01-05/);
      assert.match(html, method === "stars" ? /48 Stars/ : /70 ₽/);
      assert.doesNotMatch(html, /data-action="buy-device-pack"/);
      assert.equal(c.formatCheckoutPrice(plan, pack, method), method === "stars" ? "184 Stars" : "270 ₽");
    }
  }
});

test("a standalone purchase only bills remaining access and cannot add itself to the plan", () => {
  const { context: c, plan, state } = checkout(3);
  assert.equal(c.getSelectedDevicePack(), null);
  assert.equal(c.getSelectedDevicePack(true), pack);
  assert.equal(c.devicePackPrice(pack, "rub"), 30);
  assert.equal(c.formatCheckoutPrice(plan, pack, "rub"), "300 ₽");
  assert.match(c.renderDevicePackModal(), /Купить отдельно · 30 ₽/);
  plan.deviceLimitCount = 0;
  assert.doesNotMatch(c.renderDevicePackModal(), /data-action="continue-device-pack"/);
  state.data.subscription.deviceLimitCount = 0;
  assert.doesNotMatch(c.renderDevicePackModal(), /data-action="buy-device-pack"/);
});

test("custom plan months change coverage but the pack rate stays per 30 days", () => {
  const { context: c } = checkout(null);
  assert.equal(c.devicePackPrice(pack, "rub", { months: 1 }), 310);
  assert.equal(c.devicePackPrice(pack, "rub", { days: 7, months: 1 }), 70);
});
