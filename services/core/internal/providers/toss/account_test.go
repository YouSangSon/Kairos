package toss

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	ledger "omni-folio/services/core/internal/modules/ledger/contracts"
)

const (
	syntheticAccountNumber = "12345678901"
	syntheticOrderID       = "bAGzNvMOOTa5Uy0xVzYNbxDJ3Qpobwau"
)

func TestTossSnapshotNormalizesKRXScopeAndRedacts(t *testing.T) {
	script := &tossScript{t: t}
	script.steps = []func(*http.Request) *http.Response{
		tokenStep(t, "access-token-value", 86400),
		func(request *http.Request) *http.Response {
			if query := assertGet(t, request, tossAccountsPath, "access-token-value"); len(query) != 0 || request.Header.Get(tossAccountHeader) != "" {
				t.Fatalf("accounts request=%s headers=%v", request.URL, request.Header)
			}
			return tossResponse(http.StatusOK, nil, `{"result":[
				{"accountNo":"99999999999","accountSeq":9,"accountType":"PENSION_SAVINGS"},
				{"accountNo":"`+syntheticAccountNumber+`","accountSeq":7,"accountType":"BROKERAGE"},
				{"accountNo":"88888888888","accountSeq":8,"accountType":"SOMETHING_NEW"}]}`)
		},
		func(request *http.Request) *http.Response {
			if query := assertGet(t, request, tossHoldingsPath, "access-token-value"); len(query) != 0 || request.Header.Get(tossAccountHeader) != "7" {
				t.Fatalf("holdings request=%s headers=%v", request.URL, request.Header)
			}
			return tossResponse(http.StatusOK, nil, holdingsJSON("6800000", "7450000", "650000",
				holdingJSON("005930", "삼성전자", "KR", "KRW", "100", "72000", "65000", "6500000", "7200000", "700000", "0.1077"),
				holdingJSON("AAPL", "Apple Inc.", "US", "USD", "10", "178.5", "155.3", "1553", "1785", "232", "0.1494"),
				holdingJSON("000660", "SK하이닉스", "KR", "KRW", "2.50", "100000", "120000", "300000", "250000", "-50000.0", "-0.1666"),
			))
		},
		func(request *http.Request) *http.Response {
			query := assertGet(t, request, tossOrdersPath, "access-token-value")
			if query.Encode() != "status=OPEN" || request.Header.Get(tossAccountHeader) != "7" {
				t.Fatalf("orders request=%s headers=%v", request.URL, request.Header)
			}
			return tossResponse(http.StatusOK, nil, ordersJSON(`null`, `false`,
				orderJSON(syntheticOrderID, "005930", "BUY", `"70000"`, "10", "KRW", "2026-03-29T09:30:00.000+09:00", "3"),
				orderJSON("us-order", "AAPL", "BUY", `"170"`, "1", "USD", "2026-03-29T09:31:00.000+09:00", "0"),
				orderJSON("market-order", "000660", "SELL", `null`, "2", "KRW", "2026-03-29T09:05:00.250+09:00", "0"),
				orderJSON("early-order-b", "005930", "SELL", `"71000"`, "1", "KRW", "2026-03-29T09:10:00+09:00", "0"),
			))
		},
	}
	client := newSyntheticClient(t, script)
	snapshot, err := client.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if script.calls != len(script.steps) {
		t.Fatalf("requests=%d want=%d", script.calls, len(script.steps))
	}
	if snapshot.Source != "toss" || snapshot.Environment != "production" || snapshot.Exchange != "KRX" || snapshot.Currency != "KRW" ||
		snapshot.Complete || snapshot.MaskedAccount != "*******8901" || !strings.HasPrefix(snapshot.AccountRef, "toss_account_") ||
		snapshot.FetchedAt != "2026-03-25T06:00:00Z" {
		t.Fatalf("snapshot identity=%#v", snapshot)
	}
	wantTotals := ledger.BrokerTotals{PurchaseAmount: "6800000", EvaluationAmount: "7450000", UnrealizedPnL: "650000"}
	if snapshot.Totals != wantTotals {
		t.Fatalf("totals=%#v want=%#v", snapshot.Totals, wantTotals)
	}
	wantPositions := []ledger.BrokerPosition{
		{Symbol: "000660", Name: "SK하이닉스", Quantity: "2.5", AveragePurchasePrice: "120000", CurrentPrice: "100000", PurchaseAmount: "300000", EvaluationAmount: "250000", UnrealizedPnL: "-50000", ReturnRatePercent: "-16.66"},
		{Symbol: "005930", Name: "삼성전자", Quantity: "100", AveragePurchasePrice: "65000", CurrentPrice: "72000", PurchaseAmount: "6500000", EvaluationAmount: "7200000", UnrealizedPnL: "700000", ReturnRatePercent: "10.77"},
	}
	if !reflect.DeepEqual(snapshot.Positions, wantPositions) {
		t.Fatalf("positions=%#v want=%#v", snapshot.Positions, wantPositions)
	}
	if len(snapshot.OpenOrders) != 3 || snapshot.OpenOrders[1].Time != "2026-03-29T00:10:00Z" {
		t.Fatalf("orders are not in symbol then time order: %#v", snapshot.OpenOrders)
	}
	market, limit := snapshot.OpenOrders[0], snapshot.OpenOrders[2]
	if market.Symbol != "000660" || market.Side != "SELL" || market.Price != "" || market.Quantity != "2" || market.RemainingQuantity != "2" ||
		market.Time != "2026-03-29T00:05:00.25Z" || market.Status != "OPEN" || market.Name != "" || market.Exchange != "" ||
		limit.Symbol != "005930" || limit.Price != "70000" || limit.Quantity != "10" || limit.RemainingQuantity != "7" || limit.Time != "2026-03-29T00:30:00Z" ||
		!strings.HasPrefix(limit.OrderRef, "toss_order_") || limit.OrderRef == market.OrderRef {
		t.Fatalf("orders=%#v", snapshot.OpenOrders)
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{syntheticAccountNumber, syntheticOrderID, "market-order", "early-order-b", syntheticClientSecret, "access-token-value"} {
		if strings.Contains(string(encoded), secret) {
			t.Fatalf("snapshot exposes %q: %s", secret, encoded)
		}
	}
}

func TestTossSnapshotAliasesDependOnTheAliasKey(t *testing.T) {
	first := snapshotWith(t, newSyntheticClient(t, accountScript(t, emptyHoldingsAndOrders()...)))
	other := newSyntheticClient(t, accountScript(t, emptyHoldingsAndOrders()...))
	other.aliasKey = []byte(strings.Repeat("o", 32))
	second := snapshotWith(t, other)
	if first.AccountRef == second.AccountRef || len(first.AccountRef) != len("toss_account_")+24 {
		t.Fatalf("refs=%s %s", first.AccountRef, second.AccountRef)
	}
	if _, err := NewClient(Config{ClientID: syntheticClientID, ClientSecret: syntheticClientSecret, AliasKey: make([]byte, 31)}); err == nil {
		t.Fatal("accepted a short alias key")
	}
}

func TestTossSnapshotKeepsLossesAndTrimsNames(t *testing.T) {
	loss := holdingJSON("005930", "  삼성전자  ", "KR", "KRW", "3", "100", "120", "360", "300", "-60.0", "-0.1666")
	rounded := holdingJSON("000660", "SK하이닉스", "KR", "KRW", "1", "100", "100", "100", "100", "-0.0", "-0.0000")
	snapshot := snapshotWith(t, newSyntheticClient(t, accountScript(t,
		func(*http.Request) *http.Response {
			return tossResponse(http.StatusOK, nil, holdingsJSON("460", "400", "-60.0", loss, rounded))
		},
		func(*http.Request) *http.Response {
			return tossResponse(http.StatusOK, nil, ordersJSON(`null`, `false`))
		})))
	zero, negative := snapshot.Positions[0], snapshot.Positions[1]
	if snapshot.Totals.UnrealizedPnL != "-60" || negative.UnrealizedPnL != "-60" || negative.ReturnRatePercent != "-16.66" || negative.Name != "삼성전자" ||
		zero.UnrealizedPnL != "0" || zero.ReturnRatePercent != "0" {
		t.Fatalf("totals=%#v positions=%#v", snapshot.Totals, snapshot.Positions)
	}
}

func TestTossSnapshotBindsOrderAliasesToTheAccount(t *testing.T) {
	refs := make([]string, 0, 2)
	for _, number := range []string{syntheticAccountNumber, "10987654321"} {
		order := orderJSON(syntheticOrderID, "005930", "BUY", `"100"`, "1", "KRW", "2026-03-29T09:30:00+09:00", "0")
		snapshot := snapshotWith(t, newSyntheticClient(t, accountScriptFor(t, number,
			func(*http.Request) *http.Response {
				return tossResponse(http.StatusOK, nil, holdingsJSON("0", "0", "0"))
			},
			func(*http.Request) *http.Response {
				return tossResponse(http.StatusOK, nil, ordersJSON(`null`, `false`, order))
			})))
		refs = append(refs, snapshot.OpenOrders[0].OrderRef)
	}
	if refs[0] == refs[1] {
		t.Fatalf("the same order ID in two accounts shares alias %s", refs[0])
	}
}

func TestTossSnapshotRejectsAccountSelection(t *testing.T) {
	for _, test := range []struct {
		name, accounts, kind string
	}{
		{"no brokerage", `[{"accountNo":"12345678901","accountSeq":1,"accountType":"PENSION_SAVINGS"}]`, "account_not_found"},
		{"empty", `[]`, "account_not_found"},
		{"null", `null`, "invalid_response"},
		{"two brokerage", `[{"accountNo":"12345678901","accountSeq":1,"accountType":"BROKERAGE"},{"accountNo":"12345678902","accountSeq":2,"accountType":"BROKERAGE"}]`, "ambiguous_account"},
		{"short number", `[{"accountNo":"1234567","accountSeq":1,"accountType":"BROKERAGE"}]`, "invalid_account"},
		{"missing seq", `[{"accountNo":"12345678901","accountType":"BROKERAGE"}]`, "invalid_account"},
		{"zero seq", `[{"accountNo":"12345678901","accountSeq":0,"accountType":"BROKERAGE"}]`, "invalid_account"},
		{"negative seq", `[{"accountNo":"12345678901","accountSeq":-1,"accountType":"BROKERAGE"}]`, "invalid_account"},
		{"string seq", `[{"accountNo":"12345678901","accountSeq":"1","accountType":"BROKERAGE"}]`, "invalid_response"},
	} {
		t.Run(test.name, func(t *testing.T) {
			script := &tossScript{t: t, steps: []func(*http.Request) *http.Response{
				tokenStep(t, "token", 86400),
				func(*http.Request) *http.Response {
					return tossResponse(http.StatusOK, nil, `{"result":`+test.accounts+`}`)
				},
			}}
			_, err := newSyntheticClient(t, script).Snapshot(context.Background())
			failure := assertTossErrorKind(t, err, test.kind)
			assertNoLeak(t, failure, "12345678901", "12345678902")
			if script.calls != 2 {
				t.Fatalf("requests=%d", script.calls)
			}
		})
	}
}

func TestTossSnapshotRejectsMalformedHoldings(t *testing.T) {
	krx := func(symbol, quantity, rate string) string {
		return holdingJSON(symbol, "종목", "KR", "KRW", quantity, "100", "100", "100", "100", "0", rate)
	}
	// changed replaces one field of a valid item, so each case breaks exactly one value.
	changed := func(old, new string) string {
		return holdingsJSON("0", "0", "0", strings.Replace(krx("005930", "1", "0"), old, new, 1))
	}
	empty := holdingsJSON("0", "0", "0")
	for _, test := range []struct {
		name, body, kind string
	}{
		{"unknown market", holdingsJSON("0", "0", "0", holdingJSON("7203", "Toyota", "JP", "JPY", "1", "1", "1", "1", "1", "0", "0")), "unsupported_position"},
		{"kr in usd", holdingsJSON("0", "0", "0", holdingJSON("005930", "삼성전자", "KR", "USD", "1", "1", "1", "1", "1", "0", "0")), "unsupported_position"},
		{"alphanumeric krx code", holdingsJSON("0", "0", "0", krx("0101N0", "1", "0")), "unsupported_position"},
		{"duplicate symbol", holdingsJSON("0", "0", "0", krx("005930", "1", "0"), krx("005930", "2", "0")), "invalid_holding"},
		{"negative quantity", holdingsJSON("0", "0", "0", krx("005930", "-1", "0")), "invalid_holding"},
		{"grouped decimal", holdingsJSON("0", "0", "0", krx("005930", "1,000", "0")), "invalid_holding"},
		{"bad rate", holdingsJSON("0", "0", "0", krx("005930", "1", "10%")), "invalid_holding"},
		{"plus rate", holdingsJSON("0", "0", "0", krx("005930", "1", "+0.1")), "invalid_holding"},
		{"too long signed rate", holdingsJSON("0", "0", "0", krx("005930", "1", "-0."+strings.Repeat("1", 28))), "invalid_holding"},
		{"control name", changed("종목", `\u0007`), "invalid_holding"},
		{"long name", changed("종목", strings.Repeat("가", 81)), "invalid_holding"},
		{"us in krw", holdingsJSON("0", "0", "0", holdingJSON("AAPL", "Apple", "US", "KRW", "1", "1", "1", "1", "1", "0", "0")), "unsupported_position"},
		{"missing name", changed(`"name":"종목",`, ``), "invalid_holding"},
		{"missing quantity", changed(`"quantity":"1",`, ``), "invalid_holding"},
		{"null quantity", changed(`"quantity":"1"`, `"quantity":null`), "invalid_holding"},
		{"missing last price", changed(`"lastPrice":"100",`, ``), "invalid_holding"},
		{"grouped last price", changed(`"lastPrice":"100"`, `"lastPrice":"1,000"`), "invalid_holding"},
		{"negative last price", changed(`"lastPrice":"100"`, `"lastPrice":"-100"`), "invalid_holding"},
		{"exponent average price", changed(`"averagePurchasePrice":"100"`, `"averagePurchasePrice":"1e2"`), "invalid_holding"},
		{"negative purchase amount", changed(`"purchaseAmount":"100"`, `"purchaseAmount":"-100"`), "invalid_holding"},
		{"bad evaluation amount", changed(`"purchaseAmount":"100","amount":"100"`, `"purchaseAmount":"100","amount":"x"`), "invalid_holding"},
		{"missing profit amount", changed(`"profitLoss":{"amount":"0",`, `"profitLoss":{`), "invalid_holding"},
		{"missing rate", changed(`"rate":"0","rateAfterCost"`, `"rateAfterCost"`), "invalid_holding"},
		{"bad krw total", holdingsJSON("-1", "0", "0"), "invalid_holding"},
		{"null krw total", strings.Replace(empty, `"totalPurchaseAmount":{"krw":"0"`, `"totalPurchaseAmount":{"krw":null`, 1), "invalid_holding"},
		{"negative krw evaluation", holdingsJSON("0", "-1", "0"), "invalid_holding"},
		{"grouped krw profit", holdingsJSON("0", "0", "1,0"), "invalid_holding"},
		{"missing items", `{"result":{"totalPurchaseAmount":{"krw":"0"},"marketValue":{"amount":{"krw":"0"}},"profitLoss":{"amount":{"krw":"0"}}}}`, "invalid_response"},
	} {
		t.Run(test.name, func(t *testing.T) {
			script := accountScript(t, func(*http.Request) *http.Response { return tossResponse(http.StatusOK, nil, test.body) })
			_, err := newSyntheticClient(t, script).Snapshot(context.Background())
			assertTossErrorKind(t, err, test.kind)
			if script.calls != len(script.steps) {
				t.Fatalf("requests=%d want=%d", script.calls, len(script.steps))
			}
		})
	}
}

func TestTossSnapshotRejectsMalformedOpenOrders(t *testing.T) {
	open := func(id, symbol, side, quantity, currency, orderedAt, filled string) string {
		return orderJSON(id, symbol, side, `"100"`, quantity, currency, orderedAt, filled)
	}
	at := "2026-03-29T09:30:00+09:00"
	for _, test := range []struct {
		name, body, kind string
	}{
		{"has next", ordersJSON(`null`, `true`), "invalid_pagination"},
		{"cursor", ordersJSON(`"next"`, `false`), "invalid_pagination"},
		{"missing has next", `{"result":{"orders":[],"nextCursor":null}}`, "invalid_pagination"},
		{"missing orders", `{"result":{"nextCursor":null,"hasNext":false}}`, "invalid_pagination"},
		{"overfilled", ordersJSON(`null`, `false`, open("a", "005930", "BUY", "1", "KRW", at, "2")), "invalid_order"},
		{"fully filled", ordersJSON(`null`, `false`, open("a", "005930", "BUY", "1", "KRW", at, "1")), "invalid_order"},
		{"limit without price", ordersJSON(`null`, `false`, strings.Replace(orderJSON("a", "005930", "BUY", `null`, "1", "KRW", at, "0"), `"MARKET"`, `"LIMIT"`, 1)), "invalid_order"},
		{"missing quantity", ordersJSON(`null`, `false`, strings.Replace(open("a", "005930", "BUY", "1", "KRW", at, "0"), `"quantity":"1",`, ``, 1)), "invalid_order"},
		{"missing filled quantity", ordersJSON(`null`, `false`, strings.Replace(open("a", "005930", "BUY", "1", "KRW", at, "0"), `"filledQuantity":"0",`, ``, 1)), "invalid_order"},
		{"null ordered at", ordersJSON(`null`, `false`, strings.Replace(open("a", "005930", "BUY", "1", "KRW", at, "0"), `"orderedAt":"`+at+`"`, `"orderedAt":null`, 1)), "invalid_order"},
		{"long id", ordersJSON(`null`, `false`, open(strings.Repeat("a", 257), "005930", "BUY", "1", "KRW", at, "0")), "invalid_order"},
		{"krx code in usd", ordersJSON(`null`, `false`, open("a", "005930", "BUY", "1", "USD", at, "0")), "unsupported_order"},
		{"zero quantity", ordersJSON(`null`, `false`, open("a", "005930", "BUY", "0", "KRW", at, "0")), "invalid_order"},
		{"unknown side", ordersJSON(`null`, `false`, open("a", "005930", "HOLD", "1", "KRW", at, "0")), "invalid_order"},
		{"local time", ordersJSON(`null`, `false`, open("a", "005930", "BUY", "1", "KRW", "2026-03-29T09:30:00", "0")), "invalid_order"},
		{"duplicate id", ordersJSON(`null`, `false`, open("a", "005930", "BUY", "1", "KRW", at, "0"), open("a", "000660", "BUY", "1", "KRW", at, "0")), "invalid_order"},
		{"unsafe id", ordersJSON(`null`, `false`, open("a b", "005930", "BUY", "1", "KRW", at, "0")), "invalid_order"},
		{"negative price", ordersJSON(`null`, `false`, orderJSON("a", "005930", "BUY", `"-1"`, "1", "KRW", at, "0")), "invalid_order"},
		{"alphanumeric krx code", ordersJSON(`null`, `false`, open("a", "0101N0", "BUY", "1", "KRW", at, "0")), "unsupported_order"},
		{"unknown currency", ordersJSON(`null`, `false`, open("a", "005930", "BUY", "1", "JPY", at, "0")), "unsupported_order"},
	} {
		t.Run(test.name, func(t *testing.T) {
			script := accountScript(t,
				func(*http.Request) *http.Response {
					return tossResponse(http.StatusOK, nil, holdingsJSON("0", "0", "0"))
				},
				func(*http.Request) *http.Response { return tossResponse(http.StatusOK, nil, test.body) })
			_, err := newSyntheticClient(t, script).Snapshot(context.Background())
			assertTossErrorKind(t, err, test.kind)
			if script.calls != len(script.steps) {
				t.Fatalf("requests=%d want=%d", script.calls, len(script.steps))
			}
		})
	}
}

func TestTossSnapshotStopsAtAccountScopedFailure(t *testing.T) {
	script := accountScript(t, func(*http.Request) *http.Response {
		return tossResponse(http.StatusBadRequest, nil, `{"error":{"requestId":"REQ-SECRET-ID","code":"account-header-required","message":"계좌 12345678901"}}`)
	})
	_, err := newSyntheticClient(t, script).Snapshot(context.Background())
	failure := assertTossErrorKind(t, err, "invalid_request")
	if failure.Operation != "holdings" || failure.ProviderCode != "account-header-required" || script.calls != len(script.steps) {
		t.Fatalf("error=%#v requests=%d", failure, script.calls)
	}
	assertNoLeak(t, err, "REQ-SECRET-ID", syntheticAccountNumber)
}

func accountScript(t *testing.T, after ...func(*http.Request) *http.Response) *tossScript {
	return accountScriptFor(t, syntheticAccountNumber, after...)
}

func accountScriptFor(t *testing.T, accountNumber string, after ...func(*http.Request) *http.Response) *tossScript {
	steps := []func(*http.Request) *http.Response{
		tokenStep(t, "token", 86400),
		func(*http.Request) *http.Response {
			return tossResponse(http.StatusOK, nil, `{"result":[{"accountNo":"`+accountNumber+`","accountSeq":7,"accountType":"BROKERAGE"}]}`)
		},
	}
	return &tossScript{t: t, steps: append(steps, after...)}
}

func emptyHoldingsAndOrders() []func(*http.Request) *http.Response {
	return []func(*http.Request) *http.Response{
		func(*http.Request) *http.Response {
			return tossResponse(http.StatusOK, nil, holdingsJSON("0", "0", "0"))
		},
		func(*http.Request) *http.Response {
			return tossResponse(http.StatusOK, nil, ordersJSON(`null`, `false`))
		},
	}
}

func snapshotWith(t *testing.T, client *Client) *ledger.BrokerSnapshot {
	t.Helper()
	snapshot, err := client.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func holdingsJSON(purchase, amount, pnl string, items ...string) string {
	return fmt.Sprintf(`{"result":{"totalPurchaseAmount":{"krw":%q,"usd":null},"marketValue":{"amount":{"krw":%q,"usd":null},"amountAfterCost":{"krw":"0","usd":null}},"profitLoss":{"amount":{"krw":%q,"usd":null},"amountAfterCost":{"krw":"0","usd":null},"rate":"0.0956","rateAfterCost":"0"},"dailyProfitLoss":{"amount":{"krw":"0","usd":null},"rate":"0"},"items":[%s]}}`,
		purchase, amount, pnl, strings.Join(items, ","))
}

func holdingJSON(symbol, name, country, currency, quantity, lastPrice, averagePrice, purchase, amount, pnl, rate string) string {
	return fmt.Sprintf(`{"symbol":%q,"name":%q,"marketCountry":%q,"currency":%q,"quantity":%q,"lastPrice":%q,"averagePurchasePrice":%q,"marketValue":{"purchaseAmount":%q,"amount":%q,"amountAfterCost":%q},"profitLoss":{"amount":%q,"amountAfterCost":%q,"rate":%q,"rateAfterCost":%q},"dailyProfitLoss":{"amount":"0","rate":"0"},"cost":{"commission":"0","tax":null}}`,
		symbol, name, country, currency, quantity, lastPrice, averagePrice, purchase, amount, amount, pnl, pnl, rate, rate)
}

func orderJSON(id, symbol, side, price, quantity, currency, orderedAt, filled string) string {
	orderType := "LIMIT"
	if price == `null` {
		orderType = "MARKET"
	}
	return fmt.Sprintf(`{"orderId":%q,"symbol":%q,"side":%q,"orderType":%q,"timeInForce":"DAY","status":"PENDING","price":%s,"quantity":%q,"orderAmount":null,"currency":%q,"orderedAt":%q,"canceledAt":null,"execution":{"filledQuantity":%q,"averageFilledPrice":null,"filledAmount":null,"commission":null,"tax":null,"filledAt":null,"settlementDate":null}}`,
		id, symbol, side, orderType, price, quantity, currency, orderedAt, filled)
}

func ordersJSON(nextCursor, hasNext string, orders ...string) string {
	return `{"result":{"orders":[` + strings.Join(orders, ",") + `],"nextCursor":` + nextCursor + `,"hasNext":` + hasNext + `}}`
}
