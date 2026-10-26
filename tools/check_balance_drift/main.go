package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"
)

// check_balance_drift samples addresses against the higun HTTP API and flags
// confirmed-balance vs UTXO drift — the signature of phantom balances caused
// by missing spend records (2026-10 incident class). It never touches the
// pebble stores, so it can run any time (cron-friendly, zero downtime).
//
// Detection: /balance counts every unspent income row including dust, while
// /utxos hides entries <= 1000 sat and is chain-validated by the node. For a
// healthy address the hidden value is bounded by dustCount * 1000 where
// dustCount = balance_utxo_count - utxos_count. A gap beyond that bound means
// the balance includes outputs that are spent on chain (phantom) or the two
// views disagree for another reason.
//
// Address sources: -addresses plus the output addresses of the most recent
// -recent-blocks blocks (fetched from the node RPC), capped at -max-addresses.
// Exit code 1 when drift is found, 2 on setup/IO errors.
func main() {
	var (
		apiURL       = flag.String("api", "http://127.0.0.1:8085", "higun API base URL")
		rpcURL       = flag.String("rpc", "http://172.31.168.214:9882", "node RPC URL")
		rpcUser      = flag.String("rpc-user", "showpay", "node RPC user")
		rpcPass      = flag.String("rpc-pass", "showpay88..", "node RPC password")
		addresses    = flag.String("addresses", "", "comma-separated addresses to check in addition to sampled ones")
		recentBlocks = flag.Int("recent-blocks", 3, "sample output addresses from the N most recent blocks (0 disables)")
		maxAddresses = flag.Int("max-addresses", 50, "cap on sampled addresses per run")
		toleranceSat = flag.Int64("tolerance-sat", 0, "extra slack (sat) on top of the dust bound")
		verbose      = flag.Bool("v", false, "print every sampled address, not only drifts")
	)
	flag.Parse()

	checkSet := map[string]bool{}
	for _, a := range strings.Split(*addresses, ",") {
		if a = strings.TrimSpace(a); a != "" {
			checkSet[a] = true
		}
	}

	rpc := &nodeClient{url: *rpcURL, user: *rpcUser, pass: *rpcPass}
	if *recentBlocks > 0 {
		tip, err := rpc.blockCount()
		if err != nil {
			fmt.Fprintf(os.Stderr, "node blockcount: %v\n", err)
			os.Exit(2)
		}
		for h := tip; h > tip-int64(*recentBlocks) && h > 0 && len(checkSet) < *maxAddresses; h-- {
			addrs, err := rpc.blockOutputAddresses(h)
			if err != nil {
				fmt.Fprintf(os.Stderr, "block %d: %v\n", h, err)
				continue
			}
			for _, a := range addrs {
				if len(checkSet) >= *maxAddresses {
					break
				}
				checkSet[a] = true
			}
		}
	}

	api := &apiClient{base: strings.TrimRight(*apiURL, "/")}
	list := make([]string, 0, len(checkSet))
	for a := range checkSet {
		list = append(list, a)
	}
	sort.Strings(list)

	var (
		drifted   []driftResult
		checked   int
		apiErrors int
	)

	// check runs the drift test for one address; confirmed=false on API error.
	check := func(addr string) (driftResult, bool) {
		bal, err := api.balance(addr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "balance %s: %v\n", addr, err)
			apiErrors++
			return driftResult{}, false
		}
		utxos, err := api.utxos(addr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "utxos %s: %v\n", addr, err)
			apiErrors++
			return driftResult{}, false
		}
		checked++
		sum, count := int64(0), int64(0)
		for _, u := range utxos {
			if u.IsMempool {
				continue
			}
			sum += u.Amount
			count++
		}
		return evaluate(addr, bal.ConfirmedSatoshi, bal.ConfirmedCount, sum, count, *toleranceSat), true
	}

	start := time.Now()
	for _, addr := range list {
		r, ok := check(addr)
		if !ok {
			continue
		}
		if *verbose {
			fmt.Printf("%s balance=%d hidden=%d bound=%d drift=%v\n",
				addr, r.Balance, r.HiddenSat, r.BoundSat, r.Drift)
		}
		if r.Drift {
			drifted = append(drifted, r)
		}
	}

	// Second pass: mempool→confirm transitions (and mempool-written income
	// rows) can look like drift for a few minutes. Re-check drifted addresses
	// once after a short delay and only report drifts that persist.
	if len(drifted) > 0 {
		time.Sleep(30 * time.Second)
		persistent := make([]driftResult, 0, len(drifted))
		for _, r := range drifted {
			r2, ok := check(r.Address)
			if ok && r2.Drift {
				persistent = append(persistent, r2)
			}
		}
		drifted = persistent
	}

	summary := map[string]interface{}{
		"checked":     checked,
		"drift_found": len(drifted),
		"api_errors":  apiErrors,
		"elapsed_ms":  time.Since(start).Milliseconds(),
		"drifted":     drifted,
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	enc.Encode(summary)

	if len(drifted) > 0 {
		os.Exit(1)
	}
}

type driftResult struct {
	Address   string `json:"address"`
	Balance   int64  `json:"balance_satoshi"`
	UtxoSum   int64  `json:"utxo_sum_satoshi"`
	HiddenSat int64  `json:"hidden_satoshi"`
	BoundSat  int64  `json:"bound_satoshi"`
	Drift     bool   `json:"drift"`
}

// evaluate applies the dust-bound drift test. hidden = balance - confirmed
// utxo sum; bound = hidden dust allowance (each /utxos-filtered entry is at
// most 1000 sat) plus tolerance. Negative hidden (balance below utxo sum) is
// reported as drift too.
func evaluate(addr string, balanceSat, balanceCount, utxoSum, utxoCount, toleranceSat int64) driftResult {
	hidden := balanceSat - utxoSum
	bound := (balanceCount-utxoCount)*1000 + toleranceSat
	if bound < 0 {
		bound = 0
	}
	drift := hidden > bound || hidden < 0
	return driftResult{Address: addr, Balance: balanceSat, UtxoSum: utxoSum, HiddenSat: hidden, BoundSat: bound, Drift: drift}
}
