package toss

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"omni-folio/services/core/internal/exact"
	ledger "omni-folio/services/core/internal/modules/ledger/contracts"
)

const (
	tossAccountsPath  = "/api/v1/accounts"
	tossHoldingsPath  = "/api/v1/holdings"
	tossOrdersPath    = "/api/v1/orders"
	tossAccountHeader = "X-Tossinvest-Account"
)

var (
	tossAccountNumberPattern = regexp.MustCompile(`^[0-9]{8,20}$`)
	tossOrderIDPattern       = regexp.MustCompile(`^[A-Za-z0-9_-]{1,256}$`)
	hundred                  = big.NewRat(100, 1)
)

type tossAccount struct {
	AccountNo   string `json:"accountNo"`
	AccountSeq  *int64 `json:"accountSeq"`
	AccountType string `json:"accountType"`
}

// Only the krw side of each per-currency amount is read: it sums KRW-traded
// domestic holdings, which is the KRX scope of this snapshot.
type tossKRWAmount struct {
	KRW string `json:"krw"`
}

type tossHoldings struct {
	TotalPurchaseAmount tossKRWAmount `json:"totalPurchaseAmount"`
	MarketValue         struct {
		Amount tossKRWAmount `json:"amount"`
	} `json:"marketValue"`
	ProfitLoss struct {
		Amount tossKRWAmount `json:"amount"`
	} `json:"profitLoss"`
	Items []tossHolding `json:"items"`
}

type tossHolding struct {
	Symbol               string `json:"symbol"`
	Name                 string `json:"name"`
	MarketCountry        string `json:"marketCountry"`
	Currency             string `json:"currency"`
	Quantity             string `json:"quantity"`
	LastPrice            string `json:"lastPrice"`
	AveragePurchasePrice string `json:"averagePurchasePrice"`
	MarketValue          struct {
		PurchaseAmount string `json:"purchaseAmount"`
		Amount         string `json:"amount"`
	} `json:"marketValue"`
	ProfitLoss struct {
		Amount string `json:"amount"`
		Rate   string `json:"rate"`
	} `json:"profitLoss"`
}

type tossOrderPage struct {
	Orders     []tossOrder `json:"orders"`
	NextCursor *string     `json:"nextCursor"`
	HasNext    *bool       `json:"hasNext"`
}

type tossOrder struct {
	OrderID   string  `json:"orderId"`
	Symbol    string  `json:"symbol"`
	Side      string  `json:"side"`
	OrderType string  `json:"orderType"`
	Price     *string `json:"price"`
	Quantity  string  `json:"quantity"`
	Currency  string  `json:"currency"`
	OrderedAt string  `json:"orderedAt"`
	Execution struct {
		FilledQuantity string `json:"filledQuantity"`
	} `json:"execution"`
}

// Snapshot reads the single brokerage account's KRW-traded domestic holdings
// and open orders. It is never Complete: Toss gives no cash, loan or sellable
// quantity here, its KRW summary return rate mixes currencies, and its open
// order list omits order types the Open API cannot place. Unknown fields stay
// empty instead of being filled.
func (c *Client) Snapshot(ctx context.Context) (*ledger.BrokerSnapshot, error) {
	if c == nil {
		return nil, &TossError{Kind: "invalid_config"}
	}
	var accounts []tossAccount
	if err := c.get(ctx, "accounts", tossAccountsPath, url.Values{}, nil, &accounts); err != nil {
		return nil, err
	}
	var selected *tossAccount
	for index := range accounts {
		// Toss asks clients to tolerate unknown account types; only BROKERAGE holds stocks.
		if accounts[index].AccountType != "BROKERAGE" {
			continue
		}
		if selected != nil {
			return nil, &TossError{Kind: "ambiguous_account", Operation: "accounts"}
		}
		selected = &accounts[index]
	}
	if selected == nil {
		return nil, &TossError{Kind: "account_not_found", Operation: "accounts"}
	}
	if !tossAccountNumberPattern.MatchString(selected.AccountNo) || selected.AccountSeq == nil || *selected.AccountSeq <= 0 {
		return nil, &TossError{Kind: "invalid_account", Operation: "accounts"}
	}
	account := http.Header{tossAccountHeader: {strconv.FormatInt(*selected.AccountSeq, 10)}}

	var holdings tossHoldings
	if err := c.get(ctx, "holdings", tossHoldingsPath, url.Values{}, account, &holdings); err != nil {
		return nil, err
	}
	totals, positions, err := tossNormalizeHoldings(holdings)
	if err != nil {
		return nil, err
	}
	var page tossOrderPage
	if err := c.get(ctx, "open_orders", tossOrdersPath, url.Values{"status": {"OPEN"}}, account, &page); err != nil {
		return nil, err
	}
	accountRef := c.alias("account", selected.AccountNo)
	orders, err := c.normalizeOpenOrders(page, accountRef)
	if err != nil {
		return nil, err
	}
	number := selected.AccountNo
	return &ledger.BrokerSnapshot{
		Source: "toss", Environment: "production", Exchange: "KRX",
		AccountRef: accountRef, MaskedAccount: strings.Repeat("*", len(number)-4) + number[len(number)-4:],
		FetchedAt: c.now().UTC().Format(time.RFC3339Nano), Complete: false, Currency: "KRW",
		Totals: totals, Positions: positions, OpenOrders: orders,
	}, nil
}

func tossNormalizeHoldings(holdings tossHoldings) (ledger.BrokerTotals, []ledger.BrokerPosition, error) {
	invalid := &TossError{Kind: "invalid_holding", Operation: "holdings"}
	if holdings.Items == nil {
		return ledger.BrokerTotals{}, nil, &TossError{Kind: "invalid_response", Operation: "holdings"}
	}
	_, purchase, purchaseOK := tossDecimal(holdings.TotalPurchaseAmount.KRW)
	_, evaluation, evaluationOK := tossDecimal(holdings.MarketValue.Amount.KRW)
	_, unrealized, unrealizedOK := tossSignedDecimal(holdings.ProfitLoss.Amount.KRW)
	if !purchaseOK || !evaluationOK || !unrealizedOK {
		return ledger.BrokerTotals{}, nil, invalid
	}
	positions := make([]ledger.BrokerPosition, 0, len(holdings.Items))
	for _, item := range holdings.Items {
		if item.MarketCountry == "US" && item.Currency == "USD" {
			continue
		}
		// An unknown market or a KRX code Kairos cannot represent fails the read
		// instead of silently dropping a position from reconciliation.
		if item.MarketCountry != "KR" || item.Currency != "KRW" || !tossKRXStockPattern.MatchString(item.Symbol) {
			return ledger.BrokerTotals{}, nil, &TossError{Kind: "unsupported_position", Operation: "holdings"}
		}
		name, nameOK := tossText(item.Name)
		_, quantity, quantityOK := tossDecimal(item.Quantity)
		_, lastPrice, lastPriceOK := tossDecimal(item.LastPrice)
		_, averagePrice, averagePriceOK := tossDecimal(item.AveragePurchasePrice)
		_, positionPurchase, positionPurchaseOK := tossDecimal(item.MarketValue.PurchaseAmount)
		_, positionEvaluation, positionEvaluationOK := tossDecimal(item.MarketValue.Amount)
		_, pnl, pnlOK := tossSignedDecimal(item.ProfitLoss.Amount)
		rate, _, rateOK := tossSignedDecimal(item.ProfitLoss.Rate)
		if !nameOK || !quantityOK || !lastPriceOK || !averagePriceOK || !positionPurchaseOK || !positionEvaluationOK || !pnlOK || !rateOK {
			return ledger.BrokerTotals{}, nil, invalid
		}
		percent, err := exact.FormatDecimal(new(big.Rat).Mul(rate, hundred))
		if err != nil {
			return ledger.BrokerTotals{}, nil, invalid
		}
		positions = append(positions, ledger.BrokerPosition{
			Symbol: item.Symbol, Name: name, Quantity: quantity, AveragePurchasePrice: averagePrice, CurrentPrice: lastPrice,
			PurchaseAmount: positionPurchase, EvaluationAmount: positionEvaluation, UnrealizedPnL: pnl, ReturnRatePercent: percent,
		})
	}
	slices.SortFunc(positions, func(left, right ledger.BrokerPosition) int { return strings.Compare(left.Symbol, right.Symbol) })
	for index := 1; index < len(positions); index++ {
		if positions[index].Symbol == positions[index-1].Symbol {
			return ledger.BrokerTotals{}, nil, invalid
		}
	}
	return ledger.BrokerTotals{PurchaseAmount: purchase, EvaluationAmount: evaluation, UnrealizedPnL: unrealized}, positions, nil
}

func (c *Client) normalizeOpenOrders(page tossOrderPage, accountRef string) ([]ledger.BrokerOpenOrder, error) {
	// status=OPEN is documented to return every open order in one response.
	if page.Orders == nil || page.HasNext == nil || *page.HasNext || page.NextCursor != nil {
		return nil, &TossError{Kind: "invalid_pagination", Operation: "open_orders"}
	}
	invalid := &TossError{Kind: "invalid_order", Operation: "open_orders"}
	type timedOrder struct {
		at    time.Time
		order ledger.BrokerOpenOrder
	}
	orders := make([]timedOrder, 0, len(page.Orders))
	seen := make(map[string]bool, len(page.Orders))
	for _, row := range page.Orders {
		if row.Currency == "USD" && !tossKRXStockPattern.MatchString(row.Symbol) {
			continue
		}
		if row.Currency != "KRW" || !tossKRXStockPattern.MatchString(row.Symbol) {
			return nil, &TossError{Kind: "unsupported_order", Operation: "open_orders"}
		}
		quantity, quantityText, quantityOK := tossDecimal(row.Quantity)
		filled, _, filledOK := tossDecimal(row.Execution.FilledQuantity)
		price := ""
		priceOK := true
		if row.Price != nil {
			_, price, priceOK = tossDecimal(*row.Price)
		}
		at, err := time.Parse(time.RFC3339, row.OrderedAt)
		// An open order must have quantity left, and only a market order may omit its price.
		if !tossOrderIDPattern.MatchString(row.OrderID) || seen[row.OrderID] || row.Side != "BUY" && row.Side != "SELL" ||
			!quantityOK || !filledOK || filled.Cmp(quantity) >= 0 || !priceOK ||
			row.OrderType == "LIMIT" && row.Price == nil || err != nil {
			return nil, invalid
		}
		seen[row.OrderID] = true
		remaining, err := exact.FormatDecimal(new(big.Rat).Sub(quantity, filled))
		if err != nil {
			return nil, invalid
		}
		orders = append(orders, timedOrder{at: at, order: ledger.BrokerOpenOrder{
			OrderRef: c.alias("order", accountRef+"\x00"+row.OrderID), Symbol: row.Symbol, Status: "OPEN", Side: row.Side,
			Quantity: quantityText, Price: price, RemainingQuantity: remaining, Time: at.UTC().Format(time.RFC3339Nano),
		}})
	}
	slices.SortFunc(orders, func(left, right timedOrder) int {
		return cmp.Or(strings.Compare(left.order.Symbol, right.order.Symbol), left.at.Compare(right.at), strings.Compare(left.order.OrderRef, right.order.OrderRef))
	})
	result := make([]ledger.BrokerOpenOrder, len(orders))
	for index, item := range orders {
		result[index] = item.order
	}
	return result, nil
}

func (c *Client) alias(kind, raw string) string {
	mac := hmac.New(sha256.New, c.aliasKey)
	mac.Write([]byte(kind))
	mac.Write([]byte{0})
	mac.Write([]byte(raw))
	return "toss_" + kind + "_" + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:18])
}

// tossSignedDecimal accepts the leading minus Toss uses for losses. A rounded
// "-0.0000" is exactly zero and becomes "0" instead of failing the read.
func tossSignedDecimal(raw string) (*big.Rat, string, bool) {
	unsigned, negative := strings.CutPrefix(raw, "-")
	number, text, ok := tossDecimal(unsigned)
	if !ok || len(raw) > maxDecimalLength {
		return nil, "", false
	}
	if negative && number.Sign() != 0 {
		number.Neg(number)
		text = "-" + text
	}
	return number, text, true
}

func tossText(raw string) (string, bool) {
	value := strings.TrimSpace(raw)
	if value == "" || !utf8.ValidString(value) || utf8.RuneCountInString(value) > 80 {
		return "", false
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			return "", false
		}
	}
	return value, true
}
