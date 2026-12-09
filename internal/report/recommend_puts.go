package report

import (
	"fmt"
	"io"
	"sort"
	"text/tabwriter"
	"time"

	"github.com/branonm/options-book/internal/config"
	"github.com/branonm/options-book/internal/rules"
	"github.com/branonm/options-book/internal/snapshot"
	"github.com/branonm/options-book/internal/strategy/wheel"
)

// RecommendPuts lists the puts that pass every ticket check for each request, one table per underlying,
// then the picks' collateral together against buying power. Exit code 1 when no request has a pick.
// Every request names its own account; a request's Portfolio, when set, is the live get_portfolio.
func RecommendPuts(w io.Writer, cfg *config.Book, r *rules.Rules, at snapshot.At, asOf time.Time, reqs []wheel.PutRequest, asJSON bool) (int, error) {
	if len(reqs) == 0 {
		return 0, fmt.Errorf("recommend for puts needs at least one symbol")
	}
	recs := make([]*wheel.PutRecommendation, 0, len(reqs))
	code := 1
	for _, req := range reqs {
		// A fresh book per request: judging one symbol must not carry another's state.
		_, bk, err := Assemble(cfg, at, asOf)
		if err != nil {
			return 0, err
		}
		rc, err := bk.RecommendPuts(r, req)
		if err != nil {
			return 0, err
		}
		if rc.Pick != nil {
			code = 0
		}
		recs = append(recs, rc)
	}
	coll := wheel.CollateralFor(recs)
	if asJSON {
		return code, emit(w, struct {
			Recommendations []*wheel.PutRecommendation `json:"recommendations"`
			Collateral      []wheel.Collateral         `json:"collateral"`
		}{recs, coll})
	}
	for i, rc := range recs {
		if i > 0 {
			fmt.Fprintln(w)
		}
		printPutRecommendation(w, r, rc)
	}
	printCollateral(w, recs, coll)
	return code, nil
}

func printPutRecommendation(out io.Writer, r *rules.Rules, rc *wheel.PutRecommendation) {
	band := r.DeltaBands.AcquisitionPut
	if rc.Kind == wheel.TradeIncomePut {
		band = r.DeltaBands.IncomePut
	}
	fmt.Fprintf(out, "# %s %s %s — spot %s", rc.Account, rc.Symbol, rc.Kind, usd(rc.Spot))
	if rc.BuyingPower != nil {
		fmt.Fprintf(out, " · buying power %s", usd(*rc.BuyingPower))
	}
	if rc.SnapshotBuyingPower != nil && (rc.BuyingPower == nil || !rc.SnapshotBuyingPower.Equal(*rc.BuyingPower)) {
		fmt.Fprintf(out, " (the sealed snapshot says %s; the live figure is used)", usd(*rc.SnapshotBuyingPower))
	}
	fmt.Fprint(out, "\n\n")

	if len(rc.Candidates) == 0 {
		fmt.Fprintln(out, "No contract passed every check.")
	} else {
		w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "\tEXPIRY\tDTE\tRUNG\tSTRIKE\tLIMIT\tBID/ASK\tΔ\tOI\tEXTRINSIC\tCREDIT\tIF ASSIGNED\tCOLLATERAL\tMAX LOSS\tCLOSER\t")
		for _, c := range rc.Candidates {
			mark := ""
			switch {
			case rc.Pick != nil && c.Contract == rc.Pick.Contract:
				mark = "★"
			case c.Best:
				mark = "•"
			}
			d := c.Delta.StringFixed(3)
			if !c.InBand {
				d += "↓"
			}
			ext := "$" + c.Extrinsic.StringFixed(2)
			if c.Peak {
				ext += " peak"
			}
			closer := "none"
			if c.Closer != nil {
				closer = "$" + c.Closer.Price.StringFixed(2) + " " + c.Closer.Tif
			}
			fmt.Fprintf(w, "%s\t%s\t%d\t%d\t$%s\t$%s\t%s/%s\t%s\t%d\t%s\t%s\t$%s\t%s\t%s (%s of pool)\t%s\t\n",
				mark, c.Expiry, c.DTE, c.Rung, c.Strike.String(), c.Limit.StringFixed(2),
				c.Bid.StringFixed(2), c.Ask.StringFixed(2), d, c.OI, ext, usd(c.Credit),
				c.EffectiveCost.StringFixed(2), usd(*c.CashRequired), usd(c.MaxLoss), pctOf(c.MaxLossPctPool), closer)
		}
		w.Flush()
		fmt.Fprintf(out, "\n★ pick (in band, then the emptiest rung across calls and puts together, Rule 1, then value per day) · • best for its expiry · ↓ delta under the %s–%s band · peak = most extrinsic at that expiry\n", band.Min, band.Max)
		fmt.Fprintln(out, "LIMIT is the midpoint rounded down to the tick, never below the bid. EXTRINSIC is limit less intrinsic, per share. Re-run ticket on the pick before entry.")
	}

	// The extrinsic peak can sit outside the band: say so, as Rule 8 wants it reported.
	for _, p := range rc.Peaks {
		if p.Accepted {
			continue
		}
		fmt.Fprintf(out, "Extrinsic peak at %s is $%s at $%s (Δ%s, extrinsic $%s), outside the %s–%s band: %s\n",
			p.Expiry, p.Strike.String(), p.Limit.StringFixed(2), p.Delta.StringFixed(3), p.Extrinsic.StringFixed(2), band.Min, band.Max, p.Rejections[0])
	}
	fmt.Fprintf(out, "Considered %d contracts; %d passed, %d rejected", rc.Considered, len(rc.Candidates), rc.Rejected)
	if len(rc.Reasons) > 0 {
		var ks []string
		for k := range rc.Reasons {
			ks = append(ks, k)
		}
		sort.Slice(ks, func(i, j int) bool {
			if rc.Reasons[ks[i]] != rc.Reasons[ks[j]] {
				return rc.Reasons[ks[i]] > rc.Reasons[ks[j]]
			}
			return ks[i] < ks[j]
		})
		fmt.Fprint(out, ":")
		for i, k := range ks {
			sep := ","
			if i == 0 {
				sep = ""
			}
			fmt.Fprintf(out, "%s %s ×%d", sep, k, rc.Reasons[k])
		}
	}
	fmt.Fprintln(out, ".")
}

// printCollateral totals the picks per account against buying power. With a single pick there is
// nothing to add, so nothing is printed.
func printCollateral(out io.Writer, recs []*wheel.PutRecommendation, coll []wheel.Collateral) {
	if len(recs) < 2 || len(coll) == 0 {
		for _, rc := range recs {
			if rc.Pick == nil && len(recs) > 1 {
				fmt.Fprintf(out, "%s %s: no pick.\n", rc.Account, rc.Symbol)
			}
		}
		return
	}
	fmt.Fprintln(out, "\n# Picks together")
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ACCOUNT\tPICKS\tCOLLATERAL\tBUYING POWER\t")
	for _, c := range coll {
		bp, note := "unknown", ""
		if c.BuyingPower != nil {
			bp = usd(*c.BuyingPower)
		}
		if c.Short {
			note = "OVER: the picks do not fit together"
		}
		fmt.Fprintf(w, "%s\t%d\t%s\t%s\t%s\n", c.Account, c.Picks, usd(c.Total), bp, note)
	}
	w.Flush()
	for _, rc := range recs {
		if rc.Pick == nil {
			fmt.Fprintf(out, "%s %s: no pick.\n", rc.Account, rc.Symbol)
		}
	}
}
