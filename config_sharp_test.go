package main

import (
	"encoding/json"
	"testing"
	"time"
)

func TestSharpConfigPartialOverrideKeepsOtherDefaults(t *testing.T) {
	cfg := defaults()
	raw := `{"sharp":{"min_resolved":50,"recheck_interval":"2h"},"copy":{"bankroll_usd":2500,"gate":true}}`
	if err := json.Unmarshal([]byte(raw), cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Sharp.MinResolved != 50 || cfg.Sharp.RecheckInterval.Duration != 2*time.Hour {
		t.Errorf("override not applied: %+v", cfg.Sharp)
	}
	if cfg.Sharp.MaxPValue != 0.01 || cfg.Sharp.MaxDrawdown != 0.25 || !cfg.Sharp.Enabled {
		t.Errorf("untouched sharp defaults lost: %+v", cfg.Sharp)
	}
	if cfg.Copy.BankrollUSD != 2500 || !cfg.Copy.Gate || cfg.Copy.MaxSignalAge.Duration != 45*time.Second {
		t.Errorf("copy config: %+v", cfg.Copy)
	}
}

func TestEnvOverridesForSharpAndCopy(t *testing.T) {
	t.Setenv("PT_SHARP_ENABLED", "false")
	t.Setenv("PT_BANKROLL_USD", "1234.5")
	t.Setenv("PT_COPY_GATE", "true")
	cfg := defaults()
	applyEnvOverrides(cfg)
	if cfg.Sharp.Enabled || cfg.Copy.BankrollUSD != 1234.5 || !cfg.Copy.Gate {
		t.Errorf("env overrides not applied: %+v %+v", cfg.Sharp.Enabled, cfg.Copy)
	}
}

// Real v2 payload shapes (captured from the live API) must decode into the
// structs the rest of the code reads.
func TestDecodeLiveV2Shapes(t *testing.T) {
	var pos pagedResponse[Position]
	posJSON := `{"data":[{"proxy_wallet":"0x6e","token_id":"39343","condition_id":"0x874","current_size":0.0,"avg_price":0.2429,"total_size":1751.808,"current_price":1.0,"realized_pnl":422.0637,"unrealized_pnl":0.0,"total_pnl":422.0637,"status":"CLOSED","event_id":"17570","outcome":"Yes","outcome_index":0,"opposite_token_id":"9680","end_date":"2025-02-28","last_event_at":1740935911,"first_entry_at":1738439977}],"pagination":{"limit":1,"offset":0,"has_more":true,"next_cursor":"abc"}}`
	if err := json.Unmarshal([]byte(posJSON), &pos); err != nil {
		t.Fatal(err)
	}
	p := pos.Data[0]
	if p.TokenID != "39343" || p.AvgPrice != 0.2429 || p.TotalPnL != 422.0637 || p.FirstEntryAt != 1738439977 || p.Status != "CLOSED" {
		t.Errorf("position decode: %+v", p)
	}
	if got := p.InvestedUSD(); got < 425 || got > 426 { // 0.2429 * 1751.808
		t.Errorf("InvestedUSD = %v", got)
	}
	if pos.Pagination.NextCursor == nil || *pos.Pagination.NextCursor != "abc" {
		t.Error("next_cursor not decoded")
	}

	var tr pagedResponse[Trade]
	trJSON := `{"data":[{"proxy_wallet":"0x6e","side":"BUY","token_id":"8950","condition_id":"0x01f","size":5.0,"price":0.81,"timestamp":1797319128,"slug":"btc-updown-5m-1797318900","outcome":"Down","outcome_index":999,"transaction_hash":"0x4e"}],"pagination":{"limit":1,"has_more":false,"next_cursor":null}}`
	if err := json.Unmarshal([]byte(trJSON), &tr); err != nil {
		t.Fatal(err)
	}
	if x := tr.Data[0]; x.ProxyWallet != "0x6e" || x.TokenID != "8950" || x.ConditionID != "0x01f" || x.Timestamp != 1797319128 || x.TransactionHash != "0x4e" {
		t.Errorf("trade decode: %+v", x)
	}
	if tr.Pagination.NextCursor != nil {
		t.Error("null next_cursor must decode to nil")
	}
	if !shortCryptoSlug.MatchString(tr.Data[0].Slug) {
		t.Error("live 5-minute crypto slug must match the bot rule's pattern")
	}
}
