package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/mcpauth"
	"lately/internal/nutrition"
	"lately/internal/packagelabel"
)

func TestConflictingReceiptPackageWaitsForVerifiedLabel(t *testing.T) {
	t.Run("REST", func(t *testing.T) { checkReceiptPackage(t, false) })
	t.Run("OAuth MCP", func(t *testing.T) { checkReceiptPackage(t, true) })
}

func checkReceiptPackage(t *testing.T, viaChat bool) {
	store, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	const foreign = "other-account"
	const barcode = "036000291452"
	const name = "Тестовый натуральный йогурт"
	rest := NewHandler(store, testSessions{account: owner})
	other := NewHandler(store, testSessions{account: foreign})
	encode := func(value any) string {
		t.Helper()
		body, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	cardBody := encode(nutrition.CreateProduct{Name: name, Identity: &nutrition.ProductIdentity{GTIN: barcode}})
	card := decode[nutrition.Product](t, request(rest, http.MethodPost, "/v1/products", "", cardBody), http.StatusCreated)
	decode[nutrition.Product](t, request(other, http.MethodPost, "/v1/products", "", cardBody), http.StatusCreated)
	var small = nutrition.ProductVariant{Brand: "Север", Name: name, PackageQuantityMilli: 150_000, PackageUnit: "g"}
	large := small
	large.PackageQuantityMilli = 300_000
	purchasedAt := time.Now().UTC().Add(-time.Hour)
	receiptBody := func(fd string, size *nutrition.ProductVariant, quantity int64) string {
		return encode(nutrition.CreateReceipt{
			FiscalIdentity: nutrition.FiscalReceiptIdentity{FN: "7", FD: fd, FP: "9"}, PurchasedAt: purchasedAt,
			Items: []nutrition.ReceiptItem{{Name: name, QuantityMilli: quantity, QuantityUnit: "piece",
				Identity: &nutrition.ProductIdentity{GTIN: barcode, Variant: size}}},
		})
	}
	smallBody, largeBody := receiptBody("1", &small, 2000), receiptBody("2", &large, 1000)
	a := decode[nutrition.Receipt](t, request(rest, http.MethodPost, "/v1/receipts", "", smallBody), http.StatusCreated)
	b := decode[nutrition.Receipt](t, request(rest, http.MethodPost, "/v1/receipts", "", largeBody), http.StatusCreated)
	otherReceipt := decode[nutrition.Receipt](t, request(other, http.MethodPost, "/v1/receipts", "", smallBody), http.StatusCreated)
	if a.ID == b.ID || a.Items[0].ProductID != nil || b.Items[0].ProductID != nil ||
		a.Items[0].QuantityMilli != 2000 || b.Items[0].QuantityMilli != 1000 ||
		a.Items[0].Identity.Variant.PackageQuantityMilli != 150_000 || b.Items[0].Identity.Variant.PackageQuantityMilli != 300_000 {
		t.Fatalf("receipts merged or attached without evidence: %+v / %+v", a, b)
	}
	receive := func(row nutrition.Receipt, status int) nutrition.StockLot {
		return decode[nutrition.StockLot](t, request(rest, http.MethodPost, lotsPath, "", stockReceiptBody(row.ID, 1)), status)
	}
	lotA, lotB := receive(a, http.StatusCreated), receive(b, http.StatusCreated)
	if replay := receive(a, http.StatusOK); !reflect.DeepEqual(replay, lotA) {
		t.Fatalf("receipt acknowledgement created another lot: %+v", replay)
	}

	const resource, issuer = "https://mcp.example.test/mcp", "https://auth.example.test/realms/pilot"
	binding := mcpauth.GrantBinding{Issuer: issuer, Subject: owner, ClientID: "receipt-package-test", Resource: resource}
	if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1,$2,$3)`, issuer, owner, owner); err != nil {
		t.Fatal(err)
	}
	grants := mcpauth.NewGrantStore(pool)
	scopes := []string{mcpauth.ScopeInventoryWrite, mcpauth.ScopeWrite}
	if _, err := grants.Set(ctx, owner, binding, scopes); err != nil {
		t.Fatal(err)
	}
	verifier := oauthReadTestVerifier{"stock": {Issuer: issuer, Subject: owner, ClientID: binding.ClientID, Scopes: scopes}}
	verifier["food-only"] = mcpauth.Principal{Issuer: issuer, Subject: owner, ClientID: binding.ClientID, Scopes: []string{mcpauth.ScopeWrite}}
	handler, err := NewOAuthMCPHandler(store, resource, issuer, verifier, grants)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := mealMCPClient(ctx, server.URL+"/mcp", "stock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if viaChat {
		if r := decodeStockMealTool[packageResult](t, callMCPTool(t, client, packageTool, map[string]any{"query": name})); len(r.ReceiptLots) != 0 {
			t.Fatal(r)
		}
		expectMCPToolError(t, callMCPTool(t, client, packageTool, map[string]any{"lot_id": lotA.ID, "fraction": packageFraction{1, 3}}), apiError{Code: "stock_product_mismatch"})
	}
	resolve := func(query, status string, needsPhoto bool) nutrition.CurrentStockResolution {
		t.Helper()
		call := callMCPTool(t, client, "resolve_current_stock", map[string]any{"query": query})
		result := decodeStockMealTool[nutrition.CurrentStockResolution](t, call)
		hasPhotoGuidance := false
		for _, block := range call.Content {
			if content, ok := block.(*mcp.TextContent); ok {
				hasPhotoGuidance = hasPhotoGuidance || strings.Contains(content.Text, "Only if the user wants a stock debit")
			}
		}
		if result.Status != status || hasPhotoGuidance != needsPhoto {
			t.Fatalf("unexpected resolution for %s: %+v; guidance=%t", query, result, hasPhotoGuidance)
		}
		return result
	}
	resolve(name+" 150 г", "needs_check", true)
	resolve(name+" 300 г", "needs_check", true)
	resolve("помидоры", "no_match", false)

	labelPath := "/v1/products/" + card.ID + "/package-readings"
	labelBody := func(variant *nutrition.ProductVariant) string {
		return encode(nutrition.PackageReadingInput{
			PackageRevision: "Тестовая маркировка", Identity: nutrition.ProductIdentity{GTIN: barcode, Variant: variant},
			Panels: []packagelabel.Panel{{Side: "back", SourceURL: "https://example.test/yogurt", Text: "Белок 8 г на 100 г"}},
		})
	}
	const labelTool = "record_receipt_label"
	labelArgs := func(lot, code string, v nutrition.ProductVariant) map[string]any {
		return map[string]any{"lot_id": lot, "idempotency_key": "chat-label", "identity": nutrition.ProductIdentity{GTIN: code, Variant: &v},
			"panels": []map[string]string{{"side": "back", "text": "Белок 8 г на 100 г"}}}
	}
	good := labelArgs(lotA.ID, barcode, small)
	var savedLabel receiptLabelResult
	if viaChat {
		lookup := callMCPTool(t, client, "resolve_current_stock", map[string]any{"query": name + " 150 г"})
		evidence := encode(lookup.Content)
		if !strings.Contains(evidence, lotA.ID) || strings.Contains(evidence, lotB.ID) {
			t.Fatalf("missing or ambiguous label target: %s", evidence)
		}
		restricted, err := mealMCPClient(ctx, server.URL+"/mcp", "food-only")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = restricted.Close() })
		expectMCPToolUnavailable(t, restricted, labelTool, good)
		foreignLot := decode[nutrition.StockLot](t, request(other, http.MethodPost, lotsPath, "", stockReceiptBody(otherReceipt.ID, 1)), http.StatusCreated)
		state := func() string {
			t.Helper()
			var data string
			if err := pool.QueryRow(ctx, `SELECT jsonb_build_array(
				(SELECT count(*) FROM product_package_readings),
				(SELECT count(*) FROM food_product_composition_versions),
				(SELECT jsonb_agg(s ORDER BY id) FROM product_nutrient_searches s),
				(SELECT jsonb_agg(i ORDER BY receipt_id,position) FROM food_receipt_items i)
			)::text`).Scan(&data); err != nil {
				t.Fatal(err)
			}
			return data
		}
		before := state()
		forged := labelArgs(lotA.ID, barcode, small)
		forged["product_id"] = card.ID
		expectMCPToolUnavailable(t, client, labelTool, forged)
		delete(forged, "product_id")
		forged["panels"] = []map[string]string{{"side": "back", "text": "Белок 8 г на 100 г", "source_url": "https://example.test/spoof"}}
		expectMCPToolUnavailable(t, client, labelTool, forged)
		for _, invalid := range []map[string]any{
			labelArgs(lotA.ID, barcode, large), labelArgs(lotB.ID, barcode, small),
			labelArgs(lotA.ID, "4006381333931", small), labelArgs(foreignLot.ID, barcode, small),
		} {
			if result := callMCPTool(t, client, labelTool, invalid); !result.IsError || result.StructuredContent != nil {
				t.Fatalf("unsafe label accepted: %+v", result)
			}
		}
		if before != state() {
			t.Fatal("rejected label changed receipt, reading, composition or queue")
		}
		savedLabel = decodeStockMealTool[receiptLabelResult](t, callMCPTool(t, client, labelTool, good))
		id := savedLabel.ReadingID
		if id == "" || savedLabel.ProductID != card.ID || savedLabel.LotID != lotA.ID {
			t.Fatalf("wrong label receipt: %+v", savedLabel)
		}
		reading := decode[nutrition.PackageReading](t, request(rest, http.MethodGet, labelPath+"/"+id, "", ""), http.StatusOK)
		if len(reading.Panels) != 1 || reading.Panels[0].SourceURL != "https://mcp.example.test"+labelPath+"/"+id || len(reading.Claims) == 0 {
			t.Fatalf("missing evidence: %+v", reading)
		}
		changed := labelArgs(lotA.ID, barcode, small)
		changed["panels"] = []map[string]string{{"side": "back", "text": "Белок 9 г на 100 г"}}
		expectMCPToolError(t, callMCPTool(t, client, labelTool, changed), apiError{Code: "operation_id_reused"})
		expectStockBalance(t, rest, lotA.ID, 2000)
		expectStockBalance(t, rest, lotB.ID, 1000)
		if snapshot := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK); len(snapshot.Meals) != 0 || snapshot.Cursor != 0 {
			t.Fatal("label created meal")
		}
	} else {
		accepted := decode[nutrition.PackageReading](t, request(rest, http.MethodPost, labelPath, "accepted-package", labelBody(&small)), http.StatusCreated)
		expectStockError(t, request(rest, http.MethodPost, labelPath, "incorrect-package", labelBody(&large)), http.StatusConflict, "package_identity_mismatch", "")
		if replay := decode[nutrition.PackageReading](t, request(rest, http.MethodPost, labelPath, "accepted-package", labelBody(&small)), http.StatusCreated); !reflect.DeepEqual(accepted, replay) {
			t.Fatalf("retry changed the accepted label: %+v", replay)
		}
	}
	if result := decode[nutrition.Receipt](t, request(rest, http.MethodGet, "/v1/receipts/"+a.ID, "", ""), http.StatusOK); result.Items[0].ProductID != nil {
		t.Fatalf("receipt link appeared before background reconciliation: %+v", result)
	}
	catalog := &catalogNutrientFixture{}
	if processed, err := store.ProcessNextExternalNutrientSearch(ctx, catalog); err != nil || !processed || catalog.identity.GTIN != "" {
		t.Fatalf("background reconciliation = %t, %v", processed, err)
	}
	if processed, err := store.ProcessNextNutrientSearch(ctx); err != nil || processed {
		t.Fatalf("unexpected duplicate background job = %t, %v", processed, err)
	}
	if viaChat {
		replay := decodeStockMealTool[receiptLabelResult](t, callMCPTool(t, client, labelTool, labelArgs(lotA.ID, "00036000291452", small)))
		if !reflect.DeepEqual(replay, savedLabel) {
			t.Fatal("retry after reconciliation changed the reading")
		}
		if processed, err := store.ProcessNextNutrientSearch(ctx); err != nil || processed {
			t.Fatalf("retry requeued work: %v %v", processed, err)
		}
	}
	resolvedA := decode[nutrition.Receipt](t, request(rest, http.MethodPost, "/v1/receipts", "", smallBody), http.StatusOK)
	if resolvedA.ID != a.ID || !reflect.DeepEqual(resolvedA.Items[0].ReceiptItem, a.Items[0].ReceiptItem) || resolvedA.Items[0].ProductID == nil || *resolvedA.Items[0].ProductID != card.ID {
		t.Fatalf("resolved receipt changed its purchase or did not link exact evidence: %+v", resolvedA)
	}
	if saved := decode[nutrition.Receipt](t, request(rest, http.MethodPost, "/v1/receipts", "", largeBody), http.StatusOK); !reflect.DeepEqual(saved, b) {
		t.Fatalf("conflicting receipt inherited another package: %+v", saved)
	}
	if saved := decode[nutrition.Receipt](t, request(other, http.MethodGet, "/v1/receipts/"+otherReceipt.ID, "", ""), http.StatusOK); !reflect.DeepEqual(saved, otherReceipt) {
		t.Fatalf("background work changed another account's receipt: %+v", saved)
	}
	resolvedStock := resolve(name+" 150 г", "matched", false)
	if len(resolvedStock.Candidates) != 1 || len(resolvedStock.Candidates[0].Lots) != 1 ||
		resolvedStock.Candidates[0].Lots[0].LotID != lotA.ID || resolvedStock.Candidates[0].Lots[0].QuantityMilli != "2000" {
		t.Fatalf("wrong verified lot: %+v", resolvedStock)
	}
	resolve(name+" 300 г", "needs_check", true)
	resolve(name, "needs_check", true)
	// An older version of the matcher may already have written the wrong association.
	if _, err := pool.Exec(ctx, `UPDATE food_receipt_items SET product_id=$1 WHERE account_id=$2 AND receipt_id=$3`, card.ID, owner, b.ID); err != nil {
		t.Fatal(err)
	}
	resolve(name+" 150 г", "matched", false)
	resolve(name+" 300 г", "needs_check", true)
	resolve(name, "needs_check", true)
	for _, test := range []struct{ size, status string }{{"150", "matched"}, {"300", "no_match"}} {
		query := url.QueryEscape(name + " " + test.size + " г")
		purchase := decode[nutrition.PurchasedProductResolution](t, request(rest, http.MethodGet,
			purchasedProductsPath+"?q="+query, "", ""), http.StatusOK)
		if purchase.Status != test.status {
			t.Fatalf("purchase search for %s g: %+v", test.size, purchase)
		}
	}
	args := map[string]any{"idempotency_key": "verified-receipt-package", "name": name, "date": purchasedAt.Format(time.DateOnly),
		"grams": 150, "product_id": card.ID,
		"stock_debit": map[string]any{"lot_id": lotB.ID, "quantity_milli": "1000", "quantity_unit": "piece"}}
	expectMCPToolError(t, callMCPTool(t, client, "record_stock_meal", args), apiError{Code: "stock_product_mismatch"})
	args["stock_debit"].(map[string]any)["lot_id"] = lotA.ID
	recording := decodeStockMealTool[recordedStockMeal](t, callMCPTool(t, client, "record_stock_meal", args))
	if recording.StockDebit.Status != "completed" || recording.StockDebit.Debit.LotID != lotA.ID {
		t.Fatalf("stock debit did not use the verified package: %+v", recording)
	}
	if replay := decodeStockMealTool[recordedStockMeal](t, callMCPTool(t, client, "record_stock_meal", args)); !reflect.DeepEqual(recording, replay) {
		t.Fatalf("debit replay changed the receipt: before=%+v after=%+v", recording, replay)
	}
	expectStockBalance(t, rest, lotA.ID, 1000)
	expectStockBalance(t, rest, lotB.ID, 1000)
	var receipts, lots, labels, debits int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM food_receipts WHERE account_id=$1),
		(SELECT count(*) FROM inventory_lots WHERE account_id=$1), (SELECT count(*) FROM product_package_readings WHERE account_id=$1),
		(SELECT count(*) FROM meal_stock_debits WHERE account_id=$1)`, owner).Scan(&receipts, &lots, &labels, &debits); err != nil ||
		receipts != 2 || lots != 2 || labels != 1 || debits != 1 {
		t.Fatalf("unexpected counts after retries: receipts=%d lots=%d labels=%d debits=%d err=%v", receipts, lots, labels, debits, err)
	}

	totalBody := encode(nutrition.CreateReceipt{
		FiscalIdentity: nutrition.FiscalReceiptIdentity{FN: "7", FD: "3", FP: "9"}, PurchasedAt: purchasedAt,
		Items: []nutrition.ReceiptItem{{Name: name, QuantityMilli: 300_000, QuantityUnit: "g",
			Identity: &nutrition.ProductIdentity{GTIN: barcode}}},
	})
	total := decode[nutrition.Receipt](t, request(rest, http.MethodPost, "/v1/receipts", "", totalBody), http.StatusCreated)
	if total.Items[0].ProductID != nil || total.Items[0].Identity.Variant != nil || total.Items[0].QuantityMilli != 300_000 {
		t.Fatalf("total weight became a package size or count: %+v", total)
	}
	lotTotal := receive(total, http.StatusCreated)
	resolve(name+" 150 г", "needs_check", true)
	delete(args, "product_id")
	args["idempotency_key"] = "reject-unresolved-total-weight"
	args["stock_debit"] = map[string]any{"lot_id": lotTotal.ID, "quantity_milli": "150000", "quantity_unit": "g"}
	expectMCPToolError(t, callMCPTool(t, client, "record_stock_meal", args), apiError{Code: "stock_product_mismatch"})
	expectStockBalance(t, rest, lotTotal.ID, 300_000)

	if viaChat {
		missingSize := labelArgs(lotTotal.ID, barcode, large)
		missingSize["idempotency_key"] = "weight-only"
		if !callMCPTool(t, client, labelTool, missingSize).IsError {
			t.Fatal("accepted a total as a package")
		}
		same := decode[nutrition.Receipt](t, request(rest, http.MethodPost, "/v1/receipts", "", receiptBody("4", &small, 1000)), http.StatusCreated)
		sameLot := receive(same, http.StatusCreated)
		expectMCPToolError(t, callMCPTool(t, client, labelTool, labelArgs(sameLot.ID, barcode, small)), apiError{Code: "operation_id_reused"})
		// A card with a known single-package variant can fill its missing macros.
		full := small
		full.Brand = "Тестовая марка"
		const exactCode = "4006381333931"
		fullIdentity := &nutrition.ProductIdentity{GTIN: exactCode, Variant: &full}
		fullCard := decode[nutrition.Product](t, request(rest, http.MethodPost, "/v1/products", "", encode(nutrition.CreateProduct{Name: name, Identity: fullIdentity})), http.StatusCreated)
		fullReceipt := decode[nutrition.Receipt](t, request(rest, http.MethodPost, "/v1/receipts", "", encode(nutrition.CreateReceipt{
			FiscalIdentity: nutrition.FiscalReceiptIdentity{FN: "7", FD: "5", FP: "9"}, PurchasedAt: purchasedAt,
			Items: []nutrition.ReceiptItem{{Name: name, QuantityMilli: 1000, QuantityUnit: "piece", Identity: fullIdentity}},
		})), http.StatusCreated)
		fullLot := receive(fullReceipt, http.StatusCreated)
		exact := labelArgs(fullLot.ID, exactCode, full)
		exact["idempotency_key"] = "full-label"
		exact["panels"] = []map[string]string{{"side": "back", "text": `Пищевая ценность на 100 г: жира - 0 г: белка - 8 г: углеводов - 4 г.
Энергетическая ценность на 100 г: 48 ккал`}}
		receipt := decodeStockMealTool[receiptLabelResult](t, callMCPTool(t, client, labelTool, exact))
		if receipt.ProductID != fullCard.ID || receipt.LotID != fullLot.ID {
			t.Fatalf("wrong card: %+v", receipt)
		}
		for n := 0; n < 5; n++ {
			processed, err := store.ProcessNextExternalNutrientSearch(ctx, catalog)
			if err != nil {
				t.Fatal(err)
			}
			if !processed {
				break
			}
		}
		base := "/v1/products/" + fullCard.ID
		search := decode[nutrition.NutrientSearch](t, request(rest, http.MethodGet, base+"/nutrient-search", "", ""), http.StatusOK)
		if search.CompositionVersionID == nil {
			t.Fatalf("label did not fill composition: %+v", search)
		}
		composition := decode[productCompositionResponse](t, request(rest, http.MethodGet, base+"/composition-versions/"+*search.CompositionVersionID, "", ""), http.StatusOK)
		amounts := map[string]int64{}
		for _, n := range composition.Nutrients {
			if n.AmountMilli == nil || n.BasisMilli != 100000 || n.BasisUnit != "g" {
				t.Fatalf("bad basis: %+v", n)
			}
			amounts[n.Code] = *n.AmountMilli
		}
		if composition.SourceURL != "https://mcp.example.test"+base+"/package-readings/"+receipt.ReadingID || !reflect.DeepEqual(amounts, map[string]int64{"energy": 48000, "protein": 8000, "fat": 0, "carbohydrate": 4000}) {
			t.Fatalf("bad label values: %+v %+v", amounts, composition)
		}
		expectStockBalance(t, rest, fullLot.ID, 1000)
		if _, err := grants.Set(ctx, owner, binding, []string{mcpauth.ScopeWrite}); err != nil {
			t.Fatal(err)
		}
		tools, err := client.ListTools(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, tool := range tools.Tools {
			if tool.Name == labelTool {
				t.Fatal("tool still listed after scope removal")
			}
		}
		expectMCPToolUnavailable(t, client, labelTool, good)
		if err := grants.Revoke(ctx, owner, binding); err != nil {
			t.Fatal(err)
		}
		expectMCPToolUnavailable(t, client, labelTool, good)
	}
}
