package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/mcpauth"
	"lately/internal/nutrition"
	"lately/internal/packagelabel"
)

func TestConflictingReceiptPackageWaitsForVerifiedLabel(t *testing.T) {
	t.Run("REST", func(t *testing.T) { checkReceiptPackage(t, false, false) })
	t.Run("OAuth MCP", func(t *testing.T) { checkReceiptPackage(t, true, false) })
}

func TestScopedReceiptComposition(t *testing.T) { checkReceiptPackage(t, true, true) }

func checkReceiptPackage(t *testing.T, viaChat, fullLabel bool) {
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
		text := "Белок 8 г на 100 г"
		if fullLabel {
			text = fullReceiptNutrition
		}
		return map[string]any{"lot_id": lot, "idempotency_key": "chat-label", "identity": nutrition.ProductIdentity{GTIN: code, Variant: &v},
			"panels": []map[string]string{{"side": "back", "text": text}}}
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

	if viaChat {
		finish := func() nutrition.FinishedStockLot {
			return decodeStockMealTool[nutrition.FinishedStockLot](t, callMCPTool(t, client, finishStockLotTool, map[string]any{"lot_id": lotA.ID, "confirmed": true, "idempotency_key": "close-small"}))
		}
		closed := finish()
		fresh, err := mealMCPClient(ctx, server.URL+"/mcp", "stock")
		if err != nil {
			t.Fatal(err)
		}
		defer fresh.Close()
		lookup := func(q string) packageResult {
			return decodeStockMealTool[packageResult](t, callMCPTool(t, fresh, packageTool, map[string]any{"query": q}))
		}
		h := lookup("йогурта 150 г?")
		if len(h.ReceiptLots) != 1 || h.ReceiptLots[0].LotID != lotA.ID || h.ReceiptLots[0].ReceiptID != a.ID || h.LotsHasMore || h.PortionGrams != 0 {
			t.Fatal(h)
		}
		if l := lookup("йогурта 300 г"); len(l.ReceiptLots)+len(l.Candidates) != 0 {
			t.Fatal(l)
		}
		third := func(id string) map[string]any { return map[string]any{"lot_id": id, "fraction": packageFraction{1, 3}} }
		expectMCPToolError(t, callMCPTool(t, fresh, packageTool, third(lotB.ID)), apiError{Code: "stock_product_mismatch"})
		part := decodeStockMealTool[packageResult](t, callMCPTool(t, fresh, packageTool, third(h.ReceiptLots[0].LotID)))
		if part.PortionGrams != 50 || part.Lot == nil || part.Lot.Product.ID != card.ID {
			t.Fatal(part)
		}
		input := map[string]any{"name": name, "idempotency_key": "last-third", "date": purchasedAt.Format(time.DateOnly), "grams": part.PortionGrams, "source_lot_id": part.Lot.LotID, "product_id": part.Lot.Product.ID}
		record := func() recordedStockMeal {
			result := decodeStockMealTool[recordMealItemsResult](t, callMCPTool(t, fresh, "record_meal_items", map[string]any{"items": []any{map[string]any{"recording": input}}}))
			if len(result.Items) != 1 || result.Items[0].Recording == nil {
				t.Fatal(result)
			}
			return *result.Items[0].Recording
		}
		last := record()
		if !reflect.DeepEqual(last, record()) || !reflect.DeepEqual(closed, finish()) || last.Meal.ID == recording.Meal.ID || last.StockDebit.Status != "not_requested" {
			t.Fatal(last)
		}
		expectStockBalance(t, rest, lotA.ID, 0)
		expectStockBalance(t, rest, lotB.ID, 1000)
		snap, err := store.Snapshot(ctx, owner)
		if err != nil || len(snap.Meals) != 2 || snap.Cursor != 2 {
			t.Fatal(snap, err)
		}
		days, err := store.ReadMealsFoodDayNutrition(ctx, owner, []string{last.Meal.ID})
		if err != nil || len(days) != 1 {
			t.Fatal(days, err)
		}
		search := decode[nutrition.NutrientSearch](t, request(rest, http.MethodGet, "/v1/products/"+card.ID+"/nutrient-search", "", ""), http.StatusOK)
		if search.PackageReadingID != nil || days[0].MealCount != 2 {
			t.Fatal("missing reading or meal")
		}
		day := days[0]

		if !fullLabel {
			if day.ProteinMg.Estimated == nil || day.ProteinMg.Estimated.Min != 16000 || day.ProteinMg.Known != nil || day.EnergyKcal.Known != nil {
				t.Fatal(day)
			}
		} else {
			if search.CompositionVersionID != nil || day.ProteinMg.Known == nil || *day.ProteinMg.Known != "16000" || day.EnergyKcal.Known == nil || *day.EnergyKcal.Known != "96" || day.FatG.Known == nil || *day.FatG.Known != "0" || day.CarbohydrateG.Known == nil || *day.CarbohydrateG.Known != "8" {
				t.Fatal(day)
			}
			date := last.Meal.Date
			for _, n := range []int{7, 30} {
				report, err := store.NutrientReport(ctx, owner, date, n)
				var parsed nutrition.NutrientReport
				if err != nil || json.Unmarshal([]byte(report.JSON), &parsed) != nil || len(parsed.Days) != n {
					t.Fatal(err)
				}
				d := parsed.Days[n-1]
				if d.KnownEnergyKcal == nil || *d.KnownEnergyKcal != "96" || d.MealsWithEnergy != 2 {
					t.Fatal(d)
				}
			}
			entries, err := store.MealsForExport(ctx, owner, date, date)
			if err != nil || len(entries) != 2 || entries[0].EnergyKcal != "72" || entries[1].EnergyKcal != "24" {
				t.Fatal(entries, err)
			}
			if last.Meal.CompositionVersionID == nil {
				t.Fatal("missing version")
			}
			if _, err := store.Create(ctx, owner, "unbound-version", nutrition.CreateMeal{Name: name, Date: date, Grams: 50, CompositionVersionID: last.Meal.CompositionVersionID}); err == nil {
				t.Fatal("accepted scoped version without lot")
			}
		}
		if _, err := store.RepeatMeal(ctx, owner, "unbound-copy", last.Meal.ID, nutrition.RepeatMeal{SourceRevision: last.Meal.Revision, Date: last.Meal.Date}); err != nutrition.ErrStockProductMismatch {
			t.Fatalf("unbound copy: %v", err)
		}
		input["source_lot_id"] = lotB.ID
		conflict := decodeStockMealTool[recordMealItemsResult](t, callMCPTool(t, fresh, "record_meal_items", map[string]any{"items": []any{map[string]any{"recording": input}}}))
		if len(conflict.Items) != 1 || conflict.Items[0].Error == nil || conflict.Items[0].Error.Code != "operation_id_reused" {
			t.Fatal(conflict)
		}
		bad := nutrition.CreateMeal{Name: name, Date: last.Meal.Date, Grams: 50, ProductID: &card.ID, SourceLotID: lotB.ID}
		if _, err := store.Create(ctx, owner, "wrong-package", bad); err == nil {
			t.Fatal("accepted conflicting lot")
		}
		bad.SourceLotID = ""
		generic, err := store.Create(ctx, owner, "generic-card", bad)
		if err != nil || generic.CompositionVersionID != nil || generic.ProteinEstimate != nil || generic.ProteinMg != nil {
			t.Fatal(generic, err)
		}

		if fullLabel {
			// Moving the meal before this purchase must not transplant its label to an older lot.
			older, _, err := store.CreateReceipt(ctx, owner, nutrition.CreateReceipt{FiscalIdentity: nutrition.FiscalReceiptIdentity{FN: "7", FD: "88", FP: "9"}, PurchasedAt: purchasedAt.Add(-2 * time.Hour), Items: []nutrition.ReceiptItem{{Name: name, QuantityMilli: 1000, QuantityUnit: "piece", Identity: &nutrition.ProductIdentity{GTIN: barcode, Variant: &small}}}})
			if err != nil {
				t.Fatal(err)
			}
			alternative := receive(older, http.StatusCreated)
			before, err := store.Snapshot(ctx, owner)
			if err != nil {
				t.Fatal(err)
			}
			_, err = store.CorrectMealTime(ctx, owner, "move-before-purchase", recording.Meal.ID, nutrition.CorrectMealTime{Revision: recording.Meal.Revision, ConsumedAt: purchasedAt.Add(-time.Hour)})
			if err != nutrition.ErrStockProductMismatch {
				t.Fatalf("expected lot mismatch, got %v", err)
			}
			after, err := store.Snapshot(ctx, owner)
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("changed after rejection: %v", err)
			}
			expectStockBalance(t, rest, lotA.ID, 0)
			expectStockBalance(t, rest, alternative.ID, 1000)
			return
		}
		// A second, identical receipt must not inherit the first lot's label.
		peer := receive(decode[nutrition.Receipt](t, request(rest, http.MethodPost, "/v1/receipts", "", receiptBody("89", &small, 1000)), http.StatusCreated), http.StatusCreated)
		bad.SourceLotID = peer.ID
		waiting, err := store.Create(ctx, owner, "before-first-label", bad)
		if err != nil || waiting.CompositionVersionID != nil || waiting.ProteinEstimate != nil {
			t.Fatal(waiting, err)
		}
		partial := labelArgs(peer.ID, barcode, small)
		partial["idempotency_key"] = "partial-peer"
		decodeStockMealTool[receiptLabelResult](t, callMCPTool(t, fresh, labelTool, partial))
		bad.SourceLotID = peer.ID
		neighbor, err := store.Create(ctx, owner, "neighbor", bad)
		if err != nil || neighbor.ProteinEstimate == nil {
			t.Fatal(neighbor, err)
		}
		bad.SourceLotID = lotA.ID
		removed, err := store.Create(ctx, owner, "removed", bad)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Delete(ctx, owner, "hide-portion", removed.ID, removed.Revision); err != nil {
			t.Fatal(err)
		}
		late := labelArgs(lotA.ID, barcode, small)
		late["panels"] = []map[string]string{{"side": "back", "text": fullReceiptNutrition}}
		checkStock := func(deleted bool) {
			t.Helper()
			expectStockBalance(t, rest, lotA.ID, 0)
			expectStockBalance(t, rest, lotB.ID, 1000)
			expectStockBalance(t, rest, peer.ID, 1000)
			history := lookup("йогурта 150 г?")
			found := false
			for _, lot := range history.ReceiptLots {
				found = found || lot.LotID == lotA.ID && lot.ReceiptID == a.ID
			}
			if !found || history.LotsHasMore {
				t.Fatal(history)
			}
			if wrong := lookup("йогурта 300 г"); len(wrong.ReceiptLots)+len(wrong.Candidates) != 0 {
				t.Fatal(wrong)
			}
			current := decodeStockMealTool[nutrition.CurrentStockResolution](t, callMCPTool(t, fresh, "resolve_current_stock", map[string]any{"query": name + " 150 г"}))
			if current.Status != "matched" || len(current.Candidates) != 1 || current.Candidates[0].ProductID != card.ID || len(current.Candidates[0].Lots) != 1 {
				t.Fatal("expected only the verified neighboring lot", current)
			}
			if lot := current.Candidates[0].Lots[0]; lot.LotID != peer.ID || lot.QuantityMilli != "1000" || lot.QuantityUnit != "piece" {
				t.Fatal("unexpected current lot", current)
			}
			var debitCount int
			var quantity int64
			var restored bool
			if err := pool.QueryRow(ctx, `SELECT count(*), coalesce(sum(quantity_milli), 0), coalesce(bool_and(restored_at IS NOT NULL), false)
				FROM meal_stock_debits WHERE account_id=$1 AND meal_id=$2 AND lot_id=$3`, owner, recording.Meal.ID, lotA.ID).Scan(&debitCount, &quantity, &restored); err != nil || debitCount != 1 || quantity != 1000 || restored != deleted {
				t.Fatalf("stock debit changed: count=%d quantity=%d restored=%t err=%v", debitCount, quantity, restored, err)
			}
		}
		checkLateReceiptLabel(t, store, rest, fresh, late, recording.Meal, last.Meal, checkStock, generic, neighbor, waiting)
		late["idempotency_key"] = "peer-full-label"
		late["lot_id"] = peer.ID
		decodeStockMealTool[receiptLabelResult](t, callMCPTool(t, fresh, labelTool, late))
		for _, prev := range []nutrition.Meal{neighbor, waiting} {
			updated, err := store.Meal(ctx, owner, prev.ID)
			if err != nil || updated.Revision != prev.Revision+1 || updated.CompositionVersionID == nil || updated.ProteinMg == nil || *updated.ProteinMg != 4000 {
				t.Fatal(updated, err)
			}
		}
		expectStockBalance(t, rest, lotA.ID, 0)
		expectStockBalance(t, rest, lotB.ID, 1000)
		expectStockBalance(t, rest, peer.ID, 1000)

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

const fullReceiptNutrition = "Пищевая ценность на 100 г: жира - 0 г: белка - 8 г: углеводов - 4 г.\nЭнергетическая ценность на 100 г: 48 ккал"

func checkLateReceiptLabel(t *testing.T, store *nutrition.Store, rest http.Handler, client *mcp.ClientSession, late map[string]any, first, last nutrition.Meal, checkStock func(bool), unchanged ...nutrition.Meal) {
	t.Helper()
	ctx := t.Context()
	snapshot := func() nutrition.SyncSnapshot {
		v, err := store.Snapshot(ctx, owner)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	report := func(n int) nutrition.NutrientReportDay {
		r, err := store.NutrientReport(ctx, owner, last.Date, n)
		var parsed nutrition.NutrientReport
		if err != nil || json.Unmarshal([]byte(r.JSON), &parsed) != nil || len(parsed.Days) != n {
			t.Fatal(r, err)
		}
		return parsed.Days[n-1]
	}
	for _, n := range []int{7, 30} {
		if report(n).KnownEnergyKcal != nil {
			t.Fatal("unexpected initial kcal")
		}
	}
	checkStock(false)
	beforeEdit := snapshot()
	correct := func(original nutrition.Meal, grams int, operation string) (nutrition.Meal, func() nutrition.Meal) {
		t.Helper()
		args := correctionArguments(original.ID, grams, original.Revision, operation)
		replay := func() nutrition.Meal {
			return decodeStockMealTool[nutrition.Meal](t, callMCPTool(t, client, "correct_meal_portion", args))
		}
		m := replay()
		if m.ID != original.ID || m.Grams != grams || m.Revision != original.Revision+1 || m.Date != original.Date || !reflect.DeepEqual(m.CompositionVersionID, original.CompositionVersionID) {
			t.Fatal(m)
		}
		return m, replay
	}
	firstOriginal := first
	first, replayFirst := correct(first, 100, "before-full-label")
	before := snapshot()
	if first.ProteinEstimate == nil || first.ProteinMg != nil || !reflect.DeepEqual(first.EstimatedProteinMg, &nutrition.AmountRange{Min: 8000, Max: 8000}) || before.Cursor != beforeEdit.Cursor+1 || len(before.Meals) != len(beforeEdit.Meals) || !reflect.DeepEqual(first, replayFirst()) || !reflect.DeepEqual(before, snapshot()) {
		t.Fatal("editing estimated portion or replay changed unexpected state", first)
	}
	for _, n := range []int{7, 30} {
		if d := report(n); d.KnownEnergyKcal != nil || d.MealsWithEnergy != 0 {
			t.Fatal(d)
		}
	}
	checkStock(false)
	save := func() receiptLabelResult {
		return decodeStockMealTool[receiptLabelResult](t, callMCPTool(t, client, "record_receipt_label", late))
	}
	late["idempotency_key"] = "late-full-label"
	accepted := save()
	after := snapshot()
	if after.Cursor != before.Cursor+2 || len(after.Meals) != len(before.Meals) {
		t.Fatalf("expected two updates: %d -> %d", before.Cursor, after.Cursor)
	}
	if !reflect.DeepEqual(accepted, save()) {
		t.Fatal("changed receipt")
	}
	late["idempotency_key"] = "second-reading"
	save()
	if !reflect.DeepEqual(after, snapshot()) {
		t.Fatal("replaced a pinned version")
	}
	for _, original := range unchanged {
		m, err := store.Meal(ctx, owner, original.ID)
		if err != nil || !reflect.DeepEqual(m, original) {
			t.Fatal(m, err)
		}
	}
	for _, original := range []nutrition.Meal{first, last} {
		history, err := store.History(ctx, owner, original.ID)
		if err != nil || int64(len(history)) != original.Revision+1 || !reflect.DeepEqual(history[len(history)-2], original) {
			t.Fatal(history, err)
		}
		if original.ID == first.ID && !reflect.DeepEqual(history[0], firstOriginal) {
			t.Fatal(history)
		}
		m := history[len(history)-1]
		if m.ID != original.ID || m.Revision != original.Revision+1 || m.Grams != original.Grams || m.Date != original.Date || m.ProteinEstimate != nil || m.CompositionVersionID == nil {
			t.Fatal(m)
		}
		source, err := store.MealConfirmedProteinSource(ctx, owner, m)
		if err != nil || !strings.HasSuffix(source, "/"+accepted.ReadingID) {
			t.Fatal(source, err)
		}
	}
	checkTotals := func(energy, protein, carbs string, expectedExport map[string]string) {
		t.Helper()
		days, err := store.ReadMealsFoodDayNutrition(ctx, owner, []string{last.ID})
		if err != nil || len(days) != 1 {
			t.Fatal(days, err)
		}
		day := days[0]
		if day.ProteinMg.Known == nil || *day.ProteinMg.Known != protein || day.EnergyKcal.Known == nil || *day.EnergyKcal.Known != energy || day.FatG.Known == nil || *day.FatG.Known != "0" || day.CarbohydrateG.Known == nil || *day.CarbohydrateG.Known != carbs || len(day.EnergyKcal.Missing) != len(unchanged) || day.MealCount != len(unchanged)+len(expectedExport) {
			t.Fatal(day)
		}
		for _, n := range []int{7, 30} {
			d := report(n)
			if d.KnownEnergyKcal == nil || *d.KnownEnergyKcal != energy || d.MealsWithEnergy != int64(len(expectedExport)) {
				t.Fatal(d)
			}
		}
		entries, err := store.MealsForExport(ctx, owner, last.Date, last.Date)
		if err != nil || len(entries) != len(unchanged)+len(expectedExport) {
			t.Fatal(entries, err)
		}
		want := make(map[string]string, len(entries))
		for id, energy := range expectedExport {
			want[id] = energy
		}
		for _, meal := range unchanged {
			want[meal.ID] = ""
		}
		for _, e := range entries {
			if energy, exists := want[e.Meal.ID]; !exists || e.EnergyKcal != energy {
				t.Fatal(e)
			}
			delete(want, e.Meal.ID)
		}
		if len(want) != 0 {
			t.Fatal("missing export entries", want)
		}
	}
	checkTotals("72", "12000", "6", map[string]string{first.ID: "48", last.ID: "24"})
	checkStock(false)
	current, err := store.Meal(ctx, owner, last.ID)
	if err != nil || current.Revision != last.Revision+1 || current.CompositionVersionID == nil {
		t.Fatal(current, err)
	}
	edited, replayLast := correct(current, 25, "after-full-label")
	updated := snapshot()
	if edited.ProteinMg == nil || *edited.ProteinMg != 2000 || updated.Cursor != after.Cursor+1 || len(updated.Meals) != len(after.Meals) {
		t.Fatal(edited, updated)
	}
	if !reflect.DeepEqual(edited, replayLast()) || !reflect.DeepEqual(first, replayFirst()) {
		t.Fatal("changed correction receipts")
	}
	late["idempotency_key"] = "late-full-label"
	if !reflect.DeepEqual(accepted, save()) || !reflect.DeepEqual(updated, snapshot()) {
		t.Fatal("changed on replay")
	}
	history, err := store.History(ctx, owner, last.ID)
	if err != nil || !reflect.DeepEqual(history, []nutrition.Meal{last, current, edited}) {
		t.Fatal(history, err)
	}
	checkTotals("60", "10000", "5", map[string]string{first.ID: "48", last.ID: "12"})
	checkStock(false)

	// Deleting the debited portion restores the debit record but cannot reopen a finished lot.
	confirmedFirst, err := store.Meal(ctx, owner, first.ID)
	if err != nil || confirmedFirst.Revision != first.Revision+1 || confirmedFirst.CompositionVersionID == nil {
		t.Fatal(confirmedFirst, err)
	}
	remove := func() {
		t.Helper()
		path := "/v1/meals/" + confirmedFirst.ID + "?revision=" + strconv.FormatInt(confirmedFirst.Revision, 10)
		expectStatus(t, request(rest, http.MethodDelete, path, "delete-confirmed-portion", ""), http.StatusNoContent)
	}
	remove()
	deleted := snapshot()
	if deleted.Cursor != updated.Cursor+1 || len(deleted.Meals) != len(updated.Meals)-1 {
		t.Fatal(deleted)
	}
	remove()
	if !reflect.DeepEqual(accepted, save()) || !reflect.DeepEqual(deleted, snapshot()) {
		t.Fatal("deletion or label replay changed snapshot")
	}
	if _, err := store.Meal(ctx, owner, first.ID); err != nutrition.ErrNotFound {
		t.Fatal(err)
	}
	if stillPresent, err := store.Meal(ctx, owner, last.ID); err != nil || !reflect.DeepEqual(edited, stillPresent) {
		t.Fatal(stillPresent, err)
	}
	for _, original := range unchanged {
		if m, err := store.Meal(ctx, owner, original.ID); err != nil || !reflect.DeepEqual(m, original) {
			t.Fatal(m, err)
		}
	}
	checkTotals("12", "2000", "1", map[string]string{last.ID: "12"})
	checkStock(true)
}
