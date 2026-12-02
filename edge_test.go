package main

import (
	"sync"
	"testing"
)

// 三维度：组合次序为第一个维度变化最慢。
func TestThreeDimsOrdering(t *testing.T) {
	_, h := newTestServer()
	body := map[string]any{
		"id":         "p",
		"base_cents": 100,
		"dims": []map[string]any{
			{"name": "a", "values": []map[string]any{
				{"name": "a1", "surcharge_cents": 0},
				{"name": "a2", "surcharge_cents": 0},
			}},
			{"name": "b", "values": []map[string]any{
				{"name": "b1", "surcharge_cents": 0},
				{"name": "b2", "surcharge_cents": 0},
			}},
			{"name": "c", "values": []map[string]any{
				{"name": "c1", "surcharge_cents": 0},
				{"name": "c2", "surcharge_cents": 0},
			}},
		},
	}
	code, _ := doJSON(t, h, "POST", "/products", body)
	mustCode(t, code, 201, nil)
	_, list := getSKUs(t, h, "/products/p/skus")
	want := []string{
		"a=a1|b=b1|c=c1", "a=a1|b=b1|c=c2", "a=a1|b=b2|c=c1", "a=a1|b=b2|c=c2",
		"a=a2|b=b1|c=c1", "a=a2|b=b1|c=c2", "a=a2|b=b2|c=c1", "a=a2|b=b2|c=c2",
	}
	if len(list) != 8 {
		t.Fatalf("want 8 skus, got %d", len(list))
	}
	for i, sk := range list {
		if asInt64(sk["no"]) != int64(i+1) || sk["key"] != want[i] {
			t.Fatalf("[%d] got no=%v key=%v want s%d %s", i, sk["no"], sk["key"], i+1, want[i])
		}
	}
}

// 小数字面值必须被拒绝：int64 字段收到浮点属于无法解析的请求体（400）；
// 能解析但取值非法（负数）才是 422。
func TestRejectFloats(t *testing.T) {
	_, h := newTestServer()
	code, _ := doRaw(t, h, "POST", "/products", `{"id":"x","base_cents":10.5,"dims":[{"name":"d","values":[{"name":"v","surcharge_cents":0}]}]}`)
	mustCode(t, code, 400, nil)
	code, _ = doRaw(t, h, "POST", "/products", `{"id":"x","base_cents":100,"dims":[{"name":"d","values":[{"name":"v","surcharge_cents":1.2}]}]}`)
	mustCode(t, code, 400, nil)

	buildAcceptanceProduct(t, h)
	// fixed_price_cents 走 RawMessage 二次解析，类型错误统一落到 422 语义层。
	code, _ = doRaw(t, h, "PUT", "/products/p1/skus/s1/price", `{"fixed_price_cents":9.9}`)
	mustCode(t, code, 422, nil)
	code, _ = doRaw(t, h, "POST", "/products/p1/skus/s1/stock", `{"delta":2.0}`)
	mustCode(t, code, 400, nil)
	// 布尔等错误类型同样无法解析（400）。
	code, _ = doRaw(t, h, "POST", "/products/p1/skus/s1/stock", `{"delta":true}`)
	mustCode(t, code, 400, nil)
	// 整数字面值但为负数 -> 422 语义错误。
	code, _ = doRaw(t, h, "PUT", "/products/p1/skus/s1/price", `{"fixed_price_cents":-3}`)
	mustCode(t, code, 422, nil)
}

// 失效且无固定价 -> price_cents null；设置固定价后失效仍按固定价出。
func TestRetiredPriceNullAndFixed(t *testing.T) {
	_, h := newTestServer()
	buildAcceptanceProduct(t, h)
	// s3 设固定价 7777
	code, _ := doJSON(t, h, "PUT", "/products/p1/skus/s3/price", map[string]any{"fixed_price_cents": 7777})
	mustCode(t, code, 200, nil)
	// 删除尺码 L：s3、s6 失效
	code, _ = doJSON(t, h, "DELETE", "/products/p1/dims/size/values/L", nil)
	mustCode(t, code, 200, nil)
	_, list := getSKUs(t, h, "/products/p1/skus?status=retired")
	byNo := map[int64]map[string]any{}
	for _, sk := range list {
		byNo[asInt64(sk["no"])] = sk
	}
	if byNo[3]["price_cents"] == nil {
		t.Fatalf("retired s3 with fixed price must still expose 7777")
	}
	if p := priceOrNil(byNo[3]["price_cents"]); *p != 7777 {
		t.Fatalf("s3 price = %v want 7777", byNo[3]["price_cents"])
	}
	if byNo[6]["price_cents"] != nil {
		t.Fatalf("retired s6 without fixed price must have null price, got %v", byNo[6]["price_cents"])
	}
	if byNo[6]["fixed_price_cents"] != nil {
		t.Fatalf("s6 fixed_price_cents must be null")
	}
}

// stock_to 指向的目标记录在删除后失效（本身也含别的已删取值）时，库存留在原处。
func TestStockToRetiredTargetStays(t *testing.T) {
	_, h := newTestServer()
	buildAcceptanceProduct(t, h)
	// s1 红S 加 5 件库存
	code, _ := doJSON(t, h, "POST", "/products/p1/skus/s1/stock", map[string]any{"delta": 5})
	mustCode(t, code, 200, nil)
	// 先删红色：红S(s1)、红M(s2)、红L(s3) 全部失效，库存 5 留在 s1
	code, _ = doJSON(t, h, "DELETE", "/products/p1/dims/color/values/red", nil)
	mustCode(t, code, 200, nil)
	// 再删 S 并指定 stock_to=M：s1 的同伴红M(s2) 已失效，5 件必须留在 s1
	code, resp := doJSON(t, h, "DELETE", "/products/p1/dims/size/values/S?stock_to=M", nil)
	mustCode(t, code, 200, resp)
	if trs, ok := resp["transfers"].([]any); !ok || len(trs) != 0 {
		t.Fatalf("no transfer expected when target retired, got %v", resp["transfers"])
	}
	_, list := getSKUs(t, h, "/products/p1/skus")
	for _, sk := range list {
		if asInt64(sk["no"]) == 1 {
			if asInt64(sk["stock"]) != 5 {
				t.Fatalf("s1 stock should remain 5, got %v", sk["stock"])
			}
			if sk["active"] != false {
				t.Fatalf("s1 should be retired")
			}
		}
	}
}

// 取消固定价后，生效价回到基础价+现行加价。
func TestCancelFixedPrice(t *testing.T) {
	_, h := newTestServer()
	buildAcceptanceProduct(t, h)
	code, _ := doJSON(t, h, "PUT", "/products/p1/skus/s3/price", map[string]any{"fixed_price_cents": 7777})
	mustCode(t, code, 200, nil)
	code, resp := doJSON(t, h, "PUT", "/products/p1/skus/s3/price", map[string]any{"fixed_price_cents": nil})
	mustCode(t, code, 200, resp)
	if resp["fixed_price_cents"] != nil {
		t.Fatalf("fixed_price_cents should be null")
	}
	if p := priceOrNil(resp["price_cents"]); p == nil || *p != 10500 {
		t.Fatalf("price after cancel = %v want 10500", resp["price_cents"])
	}
}

// 非法 status 查询参数返回 422。
func TestInvalidStatusFilter(t *testing.T) {
	_, h := newTestServer()
	buildAcceptanceProduct(t, h)
	code, _ := getSKUs(t, h, "/products/p1/skus?status=all")
	mustCode(t, code, 422, nil)
}

// sku_limit 回滚必须干净：被拒取值不在维度里，随后同名请求可以正常重试。
func TestSKULimitRollsBackCleanly(t *testing.T) {
	_, h := newTestServer()
	buildAcceptanceProduct(t, h) // 2×3 = 6
	// 颜色加到 3 个（9 组合）、4 个（12 组合）
	doJSON(t, h, "POST", "/products/p1/dims/color/values", map[string]any{"name": "black", "surcharge_cents": 0})
	doJSON(t, h, "POST", "/products/p1/dims/color/values", map[string]any{"name": "green", "surcharge_cents": 0})
	// 第五个颜色 -> 15 组合，超限
	code, resp := doJSON(t, h, "POST", "/products/p1/dims/color/values", map[string]any{"name": "pink", "surcharge_cents": 0})
	mustCode(t, code, 422, resp)
	if errCode(resp) != "sku_limit" {
		t.Fatalf("want sku_limit, got %v", resp)
	}
	// 同名重试仍被 duplicate 逻辑之外接受？不——pink 没留下，所以先删 green 腾位，再加 pink 应成功
	code, _ = doJSON(t, h, "DELETE", "/products/p1/dims/color/values/green", nil)
	mustCode(t, code, 200, nil)
	code, resp = doJSON(t, h, "POST", "/products/p1/dims/color/values", map[string]any{"name": "pink", "surcharge_cents": 0})
	mustCode(t, code, 201, resp)
	if cr, ok := resp["created"].([]any); !ok || len(cr) != 3 {
		t.Fatalf("pink should create 3 skus, got %v", resp["created"])
	}
}

// 零库存记录不产生 transfer 条目，但仍正常失效。
func TestZeroStockNoTransferEntry(t *testing.T) {
	_, h := newTestServer()
	buildAcceptanceProduct(t, h)
	// 只给 s1 加库存，s2 库存为 0；删除 M 并 stock_to=S
	doJSON(t, h, "POST", "/products/p1/skus/s1/stock", map[string]any{"delta": 7})
	code, resp := doJSON(t, h, "DELETE", "/products/p1/dims/size/values/M?stock_to=S", nil)
	mustCode(t, code, 200, resp)
	// 失效的是 s2、s5（基础商品仅红蓝两色），库存均为 0，所以没有任何 transfer
	if trs, ok := resp["transfers"].([]any); !ok || len(trs) != 0 {
		t.Fatalf("want no transfers for zero stock, got %v", resp["transfers"])
	}
	retired := resp["retired"].([]any)
	if len(retired) != 2 {
		t.Fatalf("want 2 retired, got %v", retired)
	}
	_, list := getSKUs(t, h, "/products/p1/skus")
	for _, sk := range list {
		if asInt64(sk["no"]) == 1 && asInt64(sk["stock"]) != 7 {
			t.Fatalf("s1 stock = %v want 7", sk["stock"])
		}
	}
}

// GET 按编号升序，失效记录也在其中。
func TestListOrderIncludesRetired(t *testing.T) {
	_, h := newTestServer()
	buildAcceptanceProduct(t, h)
	code, _ := doJSON(t, h, "DELETE", "/products/p1/dims/size/values/M", nil)
	mustCode(t, code, 200, nil)
	_, list := getSKUs(t, h, "/products/p1/skus")
	var last int64
	for _, sk := range list {
		no := asInt64(sk["no"])
		if no <= last {
			t.Fatalf("skus not ascending: %d after %d", no, last)
		}
		last = no
	}
	if len(list) != 6 {
		t.Fatalf("retired records must remain listed, got %d", len(list))
	}
}

// 并发混合：加取值与调库存同时进行，最终库存与编号仍然一致。
func TestConcurrent_Mixed(t *testing.T) {
	_, h := newTestServer()
	buildAcceptanceProduct(t, h)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 6; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			doJSON(t, h, "POST", "/products/p1/dims/color/values", map[string]any{"name": "green", "surcharge_cents": 0})
		}()
		go func() {
			defer wg.Done()
			<-start
			doJSON(t, h, "POST", "/products/p1/skus/s1/stock", map[string]any{"delta": 1})
		}()
	}
	close(start)
	wg.Wait()
	_, list := getSKUs(t, h, "/products/p1/skus")
	for _, sk := range list {
		if asInt64(sk["no"]) == 1 && asInt64(sk["stock"]) != 6 {
			t.Fatalf("s1 stock = %v want 6", sk["stock"])
		}
	}
}
