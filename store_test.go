package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// ---------- HTTP 测试辅助 ----------

func newTestServer() (*Store, http.Handler) {
	st := NewStore()
	return st, NewHandler(st).Router()
}

func doJSON(t *testing.T, h http.Handler, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var rdr *bytes.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rdr = bytes.NewReader(raw)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rdr)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	out := map[string]any{}
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("response not json: %s", rec.Body.String())
		}
	}
	return rec.Code, out
}

// doRaw 发送原始字符串请求体，用于测试坏 JSON / 类型错误。
func doRaw(t *testing.T, h http.Handler, method, path, raw string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewBufferString(raw))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	out := map[string]any{}
	if rec.Body.Len() > 0 {
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
	}
	return rec.Code, out
}

func mustCode(t *testing.T, got, want int, body map[string]any) {
	t.Helper()
	if got != want {
		t.Fatalf("status = %d, want %d, body=%v", got, want, body)
	}
}

func errCode(body map[string]any) string {
	if c, ok := body["code"].(string); ok {
		return c
	}
	return ""
}

// getSKUs 解析 GET skus 的数组响应。
func getSKUs(t *testing.T, h http.Handler, path string) (int, []map[string]any) {
	t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var list []map[string]any
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
			// 非数组响应（如 404 错误对象）：返回空列表，状态码仍可供断言。
			list = nil
		}
	}
	return rec.Code, list
}

func asInt64(v any) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int64:
		return n
	case nil:
		return 0
	}
	return 0
}

func priceOrNil(v any) *int64 {
	if v == nil {
		return nil
	}
	n := asInt64(v)
	return &n
}

// buildAcceptanceProduct 创建验收数据一/二共用的商品：
// 颜色 red/blue（加价 0/0），尺码 S/M/L（加价 0/0/500），基础价 10000。
func buildAcceptanceProduct(t *testing.T, h http.Handler) {
	t.Helper()
	body := map[string]any{
		"id":         "p1",
		"base_cents": 10000,
		"dims": []map[string]any{
			{"name": "color", "values": []map[string]any{
				{"name": "red", "surcharge_cents": 0},
				{"name": "blue", "surcharge_cents": 0},
			}},
			{"name": "size", "values": []map[string]any{
				{"name": "S", "surcharge_cents": 0},
				{"name": "M", "surcharge_cents": 0},
				{"name": "L", "surcharge_cents": 500},
			}},
		},
	}
	code, resp := doJSON(t, h, "POST", "/products", body)
	mustCode(t, code, 201, resp)
}

// ---------- 验收数据一 ----------

func TestAcceptance1_CreateAndAddBlack(t *testing.T) {
	_, h := newTestServer()
	buildAcceptanceProduct(t, h)

	code, list := getSKUs(t, h, "/products/p1/skus")
	mustCode(t, code, 200, nil)
	if len(list) != 6 {
		t.Fatalf("want 6 skus, got %d", len(list))
	}
	wantKeys := []string{
		"color=red|size=S", "color=red|size=M", "color=red|size=L",
		"color=blue|size=S", "color=blue|size=M", "color=blue|size=L",
	}
	wantPrices := []int64{10000, 10000, 10500, 10000, 10000, 10500}
	for i, sk := range list {
		if asInt64(sk["no"]) != int64(i+1) {
			t.Fatalf("sku[%d].no=%v want %d", i, sk["no"], i+1)
		}
		if sk["key"] != wantKeys[i] {
			t.Fatalf("sku[%d].key=%v want %s", i, sk["key"], wantKeys[i])
		}
		if p := priceOrNil(sk["price_cents"]); p == nil || *p != wantPrices[i] {
			t.Fatalf("sku[%d].price=%v want %d", i, sk["price_cents"], wantPrices[i])
		}
		if sk["active"] != true {
			t.Fatalf("sku[%d] should be active", i)
		}
		if sk["fixed_price_cents"] != nil || asInt64(sk["stock"]) != 0 {
			t.Fatalf("sku[%d] unexpected fixed/stock: %v", i, sk)
		}
	}

	// s2 固定价 9000，s4 固定价 9500
	code, resp := doJSON(t, h, "PUT", "/products/p1/skus/s2/price", map[string]any{"fixed_price_cents": 9000})
	mustCode(t, code, 200, resp)
	code, resp = doJSON(t, h, "PUT", "/products/p1/skus/s4/price", map[string]any{"fixed_price_cents": 9500})
	mustCode(t, code, 200, resp)

	// 库存 s1 +4, s2 +10, s3 +6
	for _, c := range []struct {
		no    string
		delta int64
	}{{"s1", 4}, {"s2", 10}, {"s3", 6}} {
		code, resp = doJSON(t, h, "POST", "/products/p1/skus/"+c.no+"/stock", map[string]any{"delta": c.delta})
		mustCode(t, code, 200, resp)
	}

	// 加入黑色，加价 300
	code, resp = doJSON(t, h, "POST", "/products/p1/dims/color/values", map[string]any{
		"name": "black", "surcharge_cents": 300,
	})
	mustCode(t, code, 201, resp)
	ints := func(v any) []int64 {
		arr := v.([]any)
		out := make([]int64, len(arr))
		for i, x := range arr {
			out[i] = asInt64(x)
		}
		return out
	}
	created := ints(resp["created"])
	if len(created) != 3 || created[0] != 7 || created[1] != 8 || created[2] != 9 {
		t.Fatalf("created = %v, want [7 8 9]", created)
	}
	if rv, ok := resp["revived"].([]any); !ok || len(rv) != 0 {
		t.Fatalf("revived should be empty, got %v", resp["revived"])
	}

	code, list = getSKUs(t, h, "/products/p1/skus")
	mustCode(t, code, 200, nil)
	if len(list) != 9 {
		t.Fatalf("want 9 skus after black, got %d", len(list))
	}
	byNo := map[int64]map[string]any{}
	for _, sk := range list {
		byNo[asInt64(sk["no"])] = sk
	}
	// 黑S = 10000+300 = 10300；黑L = 10300+500 = 10800；黑M 照抄红M(s2) 固定价 9000
	checks := map[int64]struct {
		key   string
		price int64
		fixed *int64
	}{
		7: {"color=black|size=S", 10300, nil},
		8: {"color=black|size=M", 9000, ptr(9000)},
		9: {"color=black|size=L", 10800, nil},
	}
	for no, c := range checks {
		sk := byNo[no]
		if sk["key"] != c.key {
			t.Fatalf("s%d key=%v want %s", no, sk["key"], c.key)
		}
		if p := priceOrNil(sk["price_cents"]); p == nil || *p != c.price {
			t.Fatalf("s%d price=%v want %d", no, sk["price_cents"], c.price)
		}
		if c.fixed == nil {
			if sk["fixed_price_cents"] != nil {
				t.Fatalf("s%d fixed should be null, got %v", no, sk["fixed_price_cents"])
			}
		} else if fp := priceOrNil(sk["fixed_price_cents"]); fp == nil || *fp != *c.fixed {
			t.Fatalf("s%d fixed=%v want %d", no, sk["fixed_price_cents"], *c.fixed)
		}
	}
	// 原有记录库存未受影响
	if asInt64(byNo[1]["stock"]) != 4 || asInt64(byNo[2]["stock"]) != 10 || asInt64(byNo[3]["stock"]) != 6 {
		t.Fatalf("stocks changed unexpectedly: s1=%v s2=%v s3=%v", byNo[1]["stock"], byNo[2]["stock"], byNo[3]["stock"])
	}
}

func ptr(v int64) *int64 { return &v }

// ---------- 验收数据二 ----------

func TestAcceptance2_DeleteM_ReviveAndLimit(t *testing.T) {
	_, h := newTestServer()
	buildAcceptanceProduct(t, h)
	// 复刻验收一的前置状态
	doJSON(t, h, "PUT", "/products/p1/skus/s2/price", map[string]any{"fixed_price_cents": 9000})
	doJSON(t, h, "PUT", "/products/p1/skus/s4/price", map[string]any{"fixed_price_cents": 9500})
	doJSON(t, h, "POST", "/products/p1/skus/s1/stock", map[string]any{"delta": 4})
	doJSON(t, h, "POST", "/products/p1/skus/s2/stock", map[string]any{"delta": 10})
	doJSON(t, h, "POST", "/products/p1/skus/s3/stock", map[string]any{"delta": 6})
	doJSON(t, h, "POST", "/products/p1/dims/color/values", map[string]any{"name": "black", "surcharge_cents": 300})

	// 删除尺码 M，stock_to=S
	code, resp := doJSON(t, h, "DELETE", "/products/p1/dims/size/values/M?stock_to=S", nil)
	mustCode(t, code, 200, resp)
	retired := resp["retired"].([]any)
	if len(retired) != 3 || asInt64(retired[0]) != 2 || asInt64(retired[1]) != 5 || asInt64(retired[2]) != 8 {
		t.Fatalf("retired = %v, want [2 5 8]", retired)
	}
	// s2 的 10 件转给 s1
	var gotTransfer bool
	for _, tr := range resp["transfers"].([]any) {
		m := tr.(map[string]any)
		if asInt64(m["from"]) == 2 && asInt64(m["to"]) == 1 && asInt64(m["amount"]) == 10 {
			gotTransfer = true
		}
	}
	if !gotTransfer {
		t.Fatalf("expected transfer s2->s1 of 10, got %v", resp["transfers"])
	}

	_, list := getSKUs(t, h, "/products/p1/skus")
	byNo := map[int64]map[string]any{}
	for _, sk := range list {
		byNo[asInt64(sk["no"])] = sk
	}
	if asInt64(byNo[1]["stock"]) != 14 {
		t.Fatalf("s1 stock = %v want 14", byNo[1]["stock"])
	}
	if asInt64(byNo[2]["stock"]) != 0 {
		t.Fatalf("s2 stock = %v want 0", byNo[2]["stock"])
	}
	if byNo[2]["active"] != false {
		t.Fatalf("s2 should be retired")
	}
	// 失效记录的固定价原样保留，price_cents 等于固定价
	if fp := priceOrNil(byNo[2]["fixed_price_cents"]); fp == nil || *fp != 9000 {
		t.Fatalf("s2 fixed price lost: %v", byNo[2]["fixed_price_cents"])
	}
	if p := priceOrNil(byNo[2]["price_cents"]); p == nil || *p != 9000 {
		t.Fatalf("s2 price should remain 9000 via fixed price, got %v", byNo[2]["price_cents"])
	}

	// 对失效的 s2 调库存 -> 409 sku_retired
	code, resp = doJSON(t, h, "POST", "/products/p1/skus/s2/stock", map[string]any{"delta": 1})
	mustCode(t, code, 409, resp)
	if errCode(resp) != "sku_retired" {
		t.Fatalf("want sku_retired, got %v", resp)
	}
	// 对失效的 s2 调价格同样 409 sku_retired
	code, resp = doJSON(t, h, "PUT", "/products/p1/skus/s2/price", map[string]any{"fixed_price_cents": 1})
	mustCode(t, code, 409, resp)
	if errCode(resp) != "sku_retired" {
		t.Fatalf("want sku_retired on price, got %v", resp)
	}
	// 有效记录库存合计 20：s1=14, s3=6，其余为 0
	_, activeOnly := getSKUs(t, h, "/products/p1/skus?status=active")
	var total int64
	for _, sk := range activeOnly {
		total += asInt64(sk["stock"])
	}
	if total != 20 {
		t.Fatalf("active stock total = %d want 20", total)
	}
	// status=retired 只返回失效的
	code, retiredOnly := getSKUs(t, h, "/products/p1/skus?status=retired")
	mustCode(t, code, 200, nil)
	if len(retiredOnly) != 3 {
		t.Fatalf("want 3 retired, got %d", len(retiredOnly))
	}
	for _, sk := range retiredOnly {
		if sk["active"] != false {
			t.Fatalf("retired filter returned active sku: %v", sk)
		}
	}

	// 把 M 加回来，加价 200：revived s2/s5/s8，无新编号
	code, resp = doJSON(t, h, "POST", "/products/p1/dims/size/values", map[string]any{
		"name": "M", "surcharge_cents": 200,
	})
	mustCode(t, code, 201, resp)
	rev := resp["revived"].([]any)
	if len(rev) != 3 || asInt64(rev[0]) != 2 || asInt64(rev[1]) != 5 || asInt64(rev[2]) != 8 {
		t.Fatalf("revived = %v want [2 5 8]", rev)
	}
	if cr, ok := resp["created"].([]any); !ok || len(cr) != 0 {
		t.Fatalf("created should be empty, got %v", resp["created"])
	}
	_, list = getSKUs(t, h, "/products/p1/skus")
	byNo = map[int64]map[string]any{}
	for _, sk := range list {
		byNo[asInt64(sk["no"])] = sk
	}
	if len(byNo) != 9 {
		t.Fatalf("still want 9 records, got %d", len(byNo))
	}
	// s5 无固定价：10000+200 = 10200；s2/s8 固定价 9000 不变
	if p := priceOrNil(byNo[5]["price_cents"]); p == nil || *p != 10200 {
		t.Fatalf("s5 price = %v want 10200", byNo[5]["price_cents"])
	}
	if p := priceOrNil(byNo[2]["price_cents"]); p == nil || *p != 9000 {
		t.Fatalf("s2 price = %v want 9000", byNo[2]["price_cents"])
	}
	if p := priceOrNil(byNo[8]["price_cents"]); p == nil || *p != 9000 {
		t.Fatalf("s8 price = %v want 9000", byNo[8]["price_cents"])
	}
	if asInt64(byNo[2]["stock"]) != 0 {
		t.Fatalf("revived s2 stock should stay 0, got %v", byNo[2]["stock"])
	}

	// 加尺码 XL，加价 0：created s10/s11/s12
	code, resp = doJSON(t, h, "POST", "/products/p1/dims/size/values", map[string]any{
		"name": "XL", "surcharge_cents": 0,
	})
	mustCode(t, code, 201, resp)
	created := resp["created"].([]any)
	if len(created) != 3 || asInt64(created[0]) != 10 || asInt64(created[1]) != 11 || asInt64(created[2]) != 12 {
		t.Fatalf("created = %v want [10 11 12]", created)
	}
	_, list = getSKUs(t, h, "/products/p1/skus")
	byNo = map[int64]map[string]any{}
	for _, sk := range list {
		byNo[asInt64(sk["no"])] = sk
	}
	// 红XL=10000（同伴红S s1 无固定价），蓝XL=9500（同伴蓝S s4 固定价 9500），黑XL=10300（同伴黑S s7 无固定价）
	xl := map[int64]int64{10: 10000, 11: 9500, 12: 10300}
	for no, want := range xl {
		if p := priceOrNil(byNo[no]["price_cents"]); p == nil || *p != want {
			t.Fatalf("s%d price = %v want %d", no, byNo[no]["price_cents"], want)
		}
	}
	if fp := priceOrNil(byNo[11]["fixed_price_cents"]); fp == nil || *fp != 9500 {
		t.Fatalf("s11 should inherit fixed 9500, got %v", byNo[11]["fixed_price_cents"])
	}

	// 此时 3 颜色 × 4 尺码 = 12，再加一个颜色 -> sku_limit，且不耗编号
	code, resp = doJSON(t, h, "POST", "/products/p1/dims/color/values", map[string]any{
		"name": "green", "surcharge_cents": 0,
	})
	mustCode(t, code, 422, resp)
	if errCode(resp) != "sku_limit" {
		t.Fatalf("want sku_limit, got %v", resp)
	}
	// 被拒绝的取值不存在（不留半个维度的取值）
	_, list = getSKUs(t, h, "/products/p1/skus")
	if len(list) != 12 {
		t.Fatalf("want still 12 records, got %d", len(list))
	}
	// 下一次成功新建仍拿到失败前就该拿到的编号（s13）：先删掉一个颜色值腾出空间再加
	code, resp = doJSON(t, h, "DELETE", "/products/p1/dims/color/values/black", nil)
	mustCode(t, code, 200, resp)
	code, resp = doJSON(t, h, "POST", "/products/p1/dims/color/values", map[string]any{
		"name": "green", "surcharge_cents": 0,
	})
	mustCode(t, code, 201, resp)
	created2 := resp["created"].([]any)
	// green 是新取值，对应 4 条全新组合，编号应从 s13 开始（black 的 3 条失效但编号保留）
	if len(created2) != 4 || asInt64(created2[0]) != 13 {
		t.Fatalf("after failed limit, new numbers should start at 13, got %v", created2)
	}
}

// ---------- 验收数据三 ----------

func TestAcceptance3_CascadeDeleteAndReorder(t *testing.T) {
	_, h := newTestServer()
	body := map[string]any{
		"id":         "p3",
		"base_cents": 5000,
		"dims": []map[string]any{
			{"name": "color", "values": []map[string]any{
				{"name": "red", "surcharge_cents": 0},
				{"name": "blue", "surcharge_cents": 0},
			}},
			{"name": "size", "values": []map[string]any{
				{"name": "S", "surcharge_cents": 0},
				{"name": "M", "surcharge_cents": 0},
			}},
		},
	}
	code, resp := doJSON(t, h, "POST", "/products", body)
	mustCode(t, code, 201, resp)
	// s1 红S, s2 红M, s3 蓝S, s4 蓝M
	_, list := getSKUs(t, h, "/products/p3/skus")
	wantKeys := []string{"color=red|size=S", "color=red|size=M", "color=blue|size=S", "color=blue|size=M"}
	for i, sk := range list {
		if asInt64(sk["no"]) != int64(i+1) || sk["key"] != wantKeys[i] {
			t.Fatalf("initial skus wrong at %d: %v", i, sk)
		}
	}
	doJSON(t, h, "POST", "/products/p3/skus/s1/stock", map[string]any{"delta": 3}) // 红S 3
	doJSON(t, h, "POST", "/products/p3/skus/s3/stock", map[string]any{"delta": 5}) // 蓝S 5

	// 先删红（不带 stock_to）
	code, resp = doJSON(t, h, "DELETE", "/products/p3/dims/color/values/red", nil)
	mustCode(t, code, 200, resp)
	// 再删 S，stock_to=M：蓝S(s3) 的 5 转给蓝M(s4)；红S(s1) 已失效，库存 3 留原处
	code, resp = doJSON(t, h, "DELETE", "/products/p3/dims/size/values/S?stock_to=M", nil)
	mustCode(t, code, 200, resp)
	_, list = getSKUs(t, h, "/products/p3/skus")
	byNo := map[int64]map[string]any{}
	for _, sk := range list {
		byNo[asInt64(sk["no"])] = sk
	}
	if asInt64(byNo[1]["stock"]) != 3 || byNo[1]["active"] != false {
		t.Fatalf("s1 should keep 3 stock while retired: %v", byNo[1])
	}
	if asInt64(byNo[3]["stock"]) != 0 || byNo[3]["active"] != false {
		t.Fatalf("s3 should be retired with 0 stock: %v", byNo[3])
	}
	if asInt64(byNo[4]["stock"]) != 5 || byNo[4]["active"] != true {
		t.Fatalf("s4 should hold 5 active stock: %v", byNo[4])
	}
	// 失效且无固定价 -> price_cents 为 null
	if byNo[1]["price_cents"] != nil {
		t.Fatalf("retired s1 without fixed price should have null price, got %v", byNo[1]["price_cents"])
	}

	// 加入红，加价 100：只有 s2（红M）恢复，s1 仍失效（S 不在）
	code, resp = doJSON(t, h, "POST", "/products/p3/dims/color/values", map[string]any{
		"name": "red", "surcharge_cents": 100,
	})
	mustCode(t, code, 201, resp)
	if rv := resp["revived"].([]any); len(rv) != 1 || asInt64(rv[0]) != 2 {
		t.Fatalf("only s2 should revive, got %v", resp["revived"])
	}
	_, list = getSKUs(t, h, "/products/p3/skus")
	byNo = map[int64]map[string]any{}
	for _, sk := range list {
		byNo[asInt64(sk["no"])] = sk
	}
	if byNo[1]["active"] != false {
		t.Fatalf("s1 must stay retired while S is gone")
	}
	if p := priceOrNil(byNo[2]["price_cents"]); p == nil || *p != 5100 {
		t.Fatalf("revived s2 price = %v want 5100", byNo[2]["price_cents"])
	}

	// 加尺码 L，加价 0：颜色次序现在是 blue, red，所以蓝L=s5，红L=s6
	code, resp = doJSON(t, h, "POST", "/products/p3/dims/size/values", map[string]any{
		"name": "L", "surcharge_cents": 0,
	})
	mustCode(t, code, 201, resp)
	created := resp["created"].([]any)
	if len(created) != 2 || asInt64(created[0]) != 5 || asInt64(created[1]) != 6 {
		t.Fatalf("created = %v want [5 6]", created)
	}
	_, list = getSKUs(t, h, "/products/p3/skus")
	byNo = map[int64]map[string]any{}
	for _, sk := range list {
		byNo[asInt64(sk["no"])] = sk
	}
	if byNo[5]["key"] != "color=blue|size=L" || byNo[6]["key"] != "color=red|size=L" {
		t.Fatalf("order wrong: s5=%v s6=%v", byNo[5]["key"], byNo[6]["key"])
	}

	// 加回 S：s1 与 s3 恢复，库存分别 3 与 0
	code, resp = doJSON(t, h, "POST", "/products/p3/dims/size/values", map[string]any{
		"name": "S", "surcharge_cents": 0,
	})
	mustCode(t, code, 201, resp)
	rv := resp["revived"].([]any)
	if len(rv) != 2 || asInt64(rv[0]) != 1 || asInt64(rv[1]) != 3 {
		t.Fatalf("revived = %v want [1 3]", rv)
	}
	_, list = getSKUs(t, h, "/products/p3/skus")
	byNo = map[int64]map[string]any{}
	for _, sk := range list {
		byNo[asInt64(sk["no"])] = sk
	}
	if asInt64(byNo[1]["stock"]) != 3 || asInt64(byNo[3]["stock"]) != 0 {
		t.Fatalf("s1 stock 3 and s3 stock 0 expected, got %v %v", byNo[1]["stock"], byNo[3]["stock"])
	}
	var total int64
	for _, sk := range list {
		if sk["active"] == true {
			total += asInt64(sk["stock"])
		}
	}
	if total != 8 {
		t.Fatalf("active stock total = %d want 8", total)
	}
}

// ---------- 并发 ----------

func TestConcurrent_DuplicateValueAdd(t *testing.T) {
	_, h := newTestServer()
	buildAcceptanceProduct(t, h) // 6 个组合，还有空间

	const n = 8
	var wg sync.WaitGroup
	start := make(chan struct{})
	statuses := make([]int, n)
	codes := make([]string, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start // 一起放行，制造同时闯过查重的窗口
			code, resp := doJSON(t, h, "POST", "/products/p1/dims/color/values", map[string]any{
				"name": "green", "surcharge_cents": 0,
			})
			statuses[i] = code
			codes[i] = errCode(resp)
		}(i)
	}
	close(start)
	wg.Wait()

	var ok201, ok409 int
	for i, st := range statuses {
		switch st {
		case 201:
			ok201++
		case 409:
			ok409++
			if codes[i] != "duplicate_value" {
				t.Fatalf("want duplicate_value, got %s", codes[i])
			}
		default:
			t.Fatalf("unexpected status %d", st)
		}
	}
	if ok201 != 1 || ok409 != n-1 {
		t.Fatalf("want exactly one 201 and %d 409, got %d/%d", n-1, ok201, ok409)
	}
	// 只新增 3 条（一个颜色 × 三个尺码），编号 s7/s8/s9 连续无空洞无重复
	_, list := getSKUs(t, h, "/products/p1/skus")
	seen := map[int64]bool{}
	var maxNo int64
	for _, sk := range list {
		no := asInt64(sk["no"])
		if seen[no] {
			t.Fatalf("duplicate no s%d", no)
		}
		seen[no] = true
		if no > maxNo {
			maxNo = no
		}
	}
	if len(list) != 9 || maxNo != 9 {
		t.Fatalf("want 9 records max no 9, got %d records max %d", len(list), maxNo)
	}
}

func TestConcurrent_StockDeduction(t *testing.T) {
	_, h := newTestServer()
	buildAcceptanceProduct(t, h)
	doJSON(t, h, "POST", "/products/p1/skus/s1/stock", map[string]any{"delta": 10})

	const n = 4
	var wg sync.WaitGroup
	start := make(chan struct{})
	statuses := make([]int, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			code, _ := doJSON(t, h, "POST", "/products/p1/skus/s1/stock", map[string]any{"delta": -6})
			statuses[i] = code
		}(i)
	}
	close(start)
	wg.Wait()

	var ok200, ok409 int
	for _, st := range statuses {
		if st == 200 {
			ok200++
		} else if st == 409 {
			ok409++
		} else {
			t.Fatalf("unexpected status %d", st)
		}
	}
	// 库存 10，每次 -6：只有一次能成功
	if ok200 != 1 || ok409 != n-1 {
		t.Fatalf("want one 200 and %d 409, got %d/%d", n-1, ok200, ok409)
	}
	_, list := getSKUs(t, h, "/products/p1/skus")
	for _, sk := range list {
		if asInt64(sk["no"]) == 1 {
			if asInt64(sk["stock"]) != 4 {
				t.Fatalf("s1 stock = %v want 4", sk["stock"])
			}
		}
	}
}

// ---------- 校验与错误码 ----------

func TestValidationAndErrorCodes(t *testing.T) {
	_, h := newTestServer()

	// 409 编号重复
	buildAcceptanceProduct(t, h)
	code, resp := doJSON(t, h, "POST", "/products", map[string]any{"id": "p1", "base_cents": 1, "dims": []map[string]any{
		{"name": "c", "values": []map[string]any{{"name": "x", "surcharge_cents": 0}}},
	}})
	mustCode(t, code, 409, resp)

	// 422：维度名重复（大小写敏感，Color 与 color 不算重复）
	code, resp = doJSON(t, h, "POST", "/products", map[string]any{"id": "p2", "base_cents": 1, "dims": []map[string]any{
		{"name": "c", "values": []map[string]any{{"name": "x", "surcharge_cents": 0}}},
		{"name": "c", "values": []map[string]any{{"name": "y", "surcharge_cents": 0}}},
	}})
	mustCode(t, code, 422, resp)
	// 大小写不同视为不同维度，应成功
	code, resp = doJSON(t, h, "POST", "/products", map[string]any{"id": "p2", "base_cents": 1, "dims": []map[string]any{
		{"name": "c", "values": []map[string]any{{"name": "x", "surcharge_cents": 0}}},
		{"name": "C", "values": []map[string]any{{"name": "y", "surcharge_cents": 0}}},
	}})
	mustCode(t, code, 201, resp)

	// 422：同维度取值名重复
	code, resp = doJSON(t, h, "POST", "/products", map[string]any{"id": "p3", "base_cents": 1, "dims": []map[string]any{
		{"name": "c", "values": []map[string]any{
			{"name": "x", "surcharge_cents": 0},
			{"name": "x", "surcharge_cents": 0},
		}},
	}})
	mustCode(t, code, 422, resp)

	// 422：负加价
	code, resp = doJSON(t, h, "POST", "/products", map[string]any{"id": "p4", "base_cents": 1, "dims": []map[string]any{
		{"name": "c", "values": []map[string]any{{"name": "x", "surcharge_cents": -1}}},
	}})
	mustCode(t, code, 422, resp)

	// 422：0 个维度 / 4 个维度
	code, _ = doJSON(t, h, "POST", "/products", map[string]any{"id": "p5", "base_cents": 1, "dims": []any{}})
	mustCode(t, code, 422, nil)
	fourDims := make([]map[string]any, 4)
	for i := range fourDims {
		fourDims[i] = map[string]any{"name": fmt.Sprintf("d%d", i), "values": []map[string]any{{"name": "v", "surcharge_cents": 0}}}
	}
	code, _ = doJSON(t, h, "POST", "/products", map[string]any{"id": "p5", "base_cents": 1, "dims": fourDims})
	mustCode(t, code, 422, nil)

	// 422 sku_limit：创建时组合数超 12（3×5=15）
	fiveVals := make([]map[string]any, 5)
	for i := range fiveVals {
		fiveVals[i] = map[string]any{"name": fmt.Sprintf("v%d", i), "surcharge_cents": 0}
	}
	code, resp = doJSON(t, h, "POST", "/products", map[string]any{"id": "p6", "base_cents": 1, "dims": []map[string]any{
		{"name": "c", "values": []map[string]any{
			{"name": "a", "surcharge_cents": 0}, {"name": "b", "surcharge_cents": 0}, {"name": "c2", "surcharge_cents": 0},
		}},
		{"name": "s", "values": fiveVals},
	}})
	mustCode(t, code, 422, resp)
	if errCode(resp) != "sku_limit" {
		t.Fatalf("want sku_limit, got %v", resp)
	}

	// 404：商品不存在
	code, resp = doJSON(t, h, "POST", "/products/nope/dims/c/values", map[string]any{"name": "z", "surcharge_cents": 0})
	mustCode(t, code, 404, resp)
	code, _ = getSKUs(t, h, "/products/nope/skus")
	mustCode(t, code, 404, nil)

	// 404：维度不存在
	code, resp = doJSON(t, h, "POST", "/products/p1/dims/nope/values", map[string]any{"name": "z", "surcharge_cents": 0})
	mustCode(t, code, 404, resp)

	// 409 duplicate_value 先于 sku_limit
	code, resp = doJSON(t, h, "POST", "/products/p1/dims/color/values", map[string]any{"name": "red", "surcharge_cents": 0})
	mustCode(t, code, 409, resp)
	if errCode(resp) != "duplicate_value" {
		t.Fatalf("want duplicate_value, got %v", resp)
	}

	// 固定价：null 取消、负数 422、字段缺失 422
	code, resp = doJSON(t, h, "PUT", "/products/p1/skus/s1/price", map[string]any{"fixed_price_cents": nil})
	mustCode(t, code, 200, resp)
	if resp["fixed_price_cents"] != nil {
		t.Fatalf("fixed price should be null after cancel")
	}
	code, _ = doJSON(t, h, "PUT", "/products/p1/skus/s1/price", map[string]any{"fixed_price_cents": -1})
	mustCode(t, code, 422, nil)
	code, _ = doJSON(t, h, "PUT", "/products/p1/skus/s1/price", map[string]any{})
	mustCode(t, code, 422, nil)

	// 库存不能为负：insufficient_stock
	code, resp = doJSON(t, h, "POST", "/products/p1/skus/s1/stock", map[string]any{"delta": -1})
	mustCode(t, code, 409, resp)
	if errCode(resp) != "insufficient_stock" {
		t.Fatalf("want insufficient_stock, got %v", resp)
	}

	// 404 编号不存在（商品存在）
	code, resp = doJSON(t, h, "POST", "/products/p1/skus/s999/stock", map[string]any{"delta": 1})
	mustCode(t, code, 404, resp)
	code, _ = doJSON(t, h, "PUT", "/products/p1/skus/s999/price", map[string]any{"fixed_price_cents": 1})
	mustCode(t, code, 404, nil)
	// 编号形态非法也是 404
	code, _ = doJSON(t, h, "POST", "/products/p1/skus/abc/stock", map[string]any{"delta": 1})
	mustCode(t, code, 404, nil)

	// 坏 JSON -> 400；字符串类型 delta -> 400
	code, _ = doRaw(t, h, "POST", "/products/p1/skus/s1/stock", "{not json")
	mustCode(t, code, 400, nil)
	code, _ = doRaw(t, h, "POST", "/products/p1/skus/s1/stock", `{"delta":"6"}`)
	mustCode(t, code, 400, nil)

	// 未知字段 -> 400
	code, _ = doRaw(t, h, "PUT", "/products/p1/skus/s1/price", `{"fixed_price_cents":1,"extra":2}`)
	mustCode(t, code, 400, nil)
}

func TestDeleteValue_ValidationOrder(t *testing.T) {
	_, h := newTestServer()
	buildAcceptanceProduct(t, h)

	// 取值不存在 -> 404（最先判断）
	code, resp := doJSON(t, h, "DELETE", "/products/p1/dims/size/values/NOPE?stock_to=S", nil)
	mustCode(t, code, 404, resp)
	// 维度不存在也是 404
	code, _ = doJSON(t, h, "DELETE", "/products/p1/dims/nope/values/S", nil)
	mustCode(t, code, 404, nil)

	// stock_to 非法（同维度不存在的取值）-> 422，先于 last_value
	code, resp = doJSON(t, h, "DELETE", "/products/p1/dims/size/values/S?stock_to=NOPE", nil)
	mustCode(t, code, 422, resp)
	// stock_to 等于自身也非法
	code, _ = doJSON(t, h, "DELETE", "/products/p1/dims/size/values/S?stock_to=S", nil)
	mustCode(t, code, 422, nil)

	// 只剩一个取值 -> 409 last_value
	oneDim := map[string]any{
		"id":         "solo",
		"base_cents": 100,
		"dims": []map[string]any{
			{"name": "c", "values": []map[string]any{{"name": "only", "surcharge_cents": 0}}},
		},
	}
	code, resp = doJSON(t, h, "POST", "/products", oneDim)
	mustCode(t, code, 201, resp)
	code, resp = doJSON(t, h, "DELETE", "/products/solo/dims/c/values/only", nil)
	mustCode(t, code, 409, resp)
	if errCode(resp) != "last_value" {
		t.Fatalf("want last_value, got %v", resp)
	}
}

func TestFailedRequestChangesNothing(t *testing.T) {
	_, h := newTestServer()
	buildAcceptanceProduct(t, h)

	// 快照
	_, before := getSKUs(t, h, "/products/p1/skus")
	snapshot, _ := json.Marshal(before)

	// 一系列必然 4xx 的请求
	doJSON(t, h, "POST", "/products/p1/dims/color/values", map[string]any{"name": "red", "surcharge_cents": 0}) // 409
	// 构造 sku_limit：颜色加 black 得到 9 组合，再加一个颜色会到 12，再加第二个超限
	doJSON(t, h, "POST", "/products/p1/dims/color/values", map[string]any{"name": "black", "surcharge_cents": 0}) // 201
	doJSON(t, h, "POST", "/products/p1/dims/color/values", map[string]any{"name": "green", "surcharge_cents": 0}) // 201 -> 12
	code, resp := doJSON(t, h, "POST", "/products/p1/dims/color/values", map[string]any{"name": "pink", "surcharge_cents": 0})
	mustCode(t, code, 422, resp)
	if errCode(resp) != "sku_limit" {
		t.Fatalf("want sku_limit got %v", resp)
	}
	doJSON(t, h, "POST", "/products/p1/skus/s1/stock", map[string]any{"delta": -999})          // 409
	doJSON(t, h, "PUT", "/products/p1/skus/s1/price", map[string]any{"fixed_price_cents": -5}) // 422
	doJSON(t, h, "DELETE", "/products/p1/dims/size/values/NOPE", nil)                          // 404

	// 失败之后再成功加一个取值（先删 green 腾位），编号应接着 12 之后，无空洞
	code, _ = doJSON(t, h, "DELETE", "/products/p1/dims/color/values/green", nil)
	mustCode(t, code, 200, nil)
	code, resp = doJSON(t, h, "POST", "/products/p1/dims/color/values", map[string]any{"name": "pink", "surcharge_cents": 0})
	mustCode(t, code, 201, resp)
	created := resp["created"].([]any)
	// 删掉 green 让 s10/s11/s12 失效；pink 是全新 key，三条全新编号从 s13 起
	if asInt64(created[0]) != 13 {
		t.Fatalf("want first new no = 13 after failed limit, got %v", created)
	}

	// 最初的 s1..s6 快照内容（库存/价格/active）完全没被失败请求改变
	_, after := getSKUs(t, h, "/products/p1/skus")
	byNo := map[int64]map[string]any{}
	for _, sk := range after {
		byNo[asInt64(sk["no"])] = sk
	}
	var beforeList []map[string]any
	_ = json.Unmarshal(snapshot, &beforeList)
	for _, sk := range beforeList {
		no := asInt64(sk["no"])
		cur := byNo[no]
		if cur["stock"] != sk["stock"] || cur["fixed_price_cents"] != sk["fixed_price_cents"] || cur["active"] != sk["active"] {
			t.Fatalf("s%d changed after failed requests: before=%v after=%v", no, sk, cur)
		}
	}
}
