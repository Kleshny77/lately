package httpapi

import (
	"context"
	"errors"
	"math/big"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"lately/internal/nutrition"
)

const packageTool = "lookup_package_portion"
const packageFirst = "Before asking for grams, check earlier portions and lookup_package_portion when available, even for a closed lot. If a receipt fails, try the matching order or label through available authorized sources. Ask only if still unresolved. "

type packageFraction struct {
	Numerator   int64 `json:"numerator"`
	Denominator int64 `json:"denominator"`
}
type packageInput struct {
	LotID    string           `json:"lot_id,omitempty"`
	Query    string           `json:"query,omitempty"`
	Fraction *packageFraction `json:"fraction,omitempty"`
}
type packageResult struct {
	Lot          *nutrition.LotPackage                 `json:"lot,omitempty"`
	Evidence     string                                `json:"evidence"`
	Candidates   []nutrition.PurchasedProductCandidate `json:"candidates,omitempty"`
	HasMore      bool                                  `json:"has_more,omitempty"`
	PortionGrams int64                                 `json:"portion_grams,omitempty"`
}

// Only an exact, whole number of grams of ONE pack can feed the meal command.
func exactPackageGrams(c nutrition.PurchasedProductCandidate, f *packageFraction) int64 {
	v := c.ReceiptVariant
	if v == nil && c.Product.Identity != nil {
		v = c.Product.Identity.Variant
	}
	if f == nil || v == nil || v.PackageUnit != "g" || v.PackageQuantityMilli <= 0 {
		return 0
	}
	g := new(big.Rat).Mul(big.NewRat(v.PackageQuantityMilli, 1000), big.NewRat(f.Numerator, f.Denominator))
	if !g.IsInt() {
		return 0
	}
	return g.Num().Int64()
}

func registerPackageTool(server *mcp.Server, store *nutrition.Store, authorizedAccount func(context.Context) string) {
	mcp.AddTool(server, &mcp.Tool{Name: packageTool, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(false)},
		Description: "Check saved package size before asking for weight. Use either query for historical receipt candidates only, or lot_id for a specific receipt lot even after closure. history_matched identifies a product, not a unique purchase or pack. Neither proves availability. Package quantities are thousandths of one package unit. Only with lot_id supply fraction of ONE pack known from explicit context or verified prior portions. Finished alone or an old balance does not prove a fraction. Missing portion_grams means no exact whole grams calculated. Never duplicate a saved meal or debit."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in packageInput) (*mcp.CallToolResult, packageResult, error) {
			var out packageResult
			account := authorizedAccount(ctx)
			if account == "" {
				return nil, out, mcpToolError(apiError{Code: "storage_error"})
			}
			if (in.LotID == "") == (in.Query == "") {
				return nil, out, mcpInvalidField("lot_id")
			}
			if f := in.Fraction; f != nil && (in.LotID == "" || f.Numerator <= 0 || f.Numerator > f.Denominator) {
				return nil, out, mcpInvalidField("fraction")
			}
			if in.Query != "" {
				r, err := store.ResolvePurchasedProduct(ctx, account, in.Query)
				if errors.Is(err, nutrition.ErrInvalidPurchasedProductQuery) {
					return nil, out, mcpInvalidField("query")
				}
				if err != nil {
					_, e := apiErrorResponse(err)
					return nil, out, mcpToolError(e)
				}
				return nil, packageResult{Evidence: "history_" + r.Status, Candidates: r.Candidates, HasMore: r.HasMore}, nil
			}
			c, err := store.ReceiptLotPackage(ctx, account, in.LotID)
			if err != nil {
				_, e := apiErrorResponse(err)
				return nil, out, mcpToolError(e)
			}
			return nil, packageResult{Evidence: "receipt_lot", Lot: &c, PortionGrams: exactPackageGrams(c.PurchasedProductCandidate, in.Fraction)}, nil
		})
}
