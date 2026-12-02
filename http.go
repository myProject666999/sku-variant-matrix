package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// ---------- 响应辅助 ----------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeAPIError(w http.ResponseWriter, e *APIError) {
	writeJSON(w, e.Status, map[string]string{"code": e.Code, "message": e.Msg})
}

// decodeJSON 严格解析：语法错误/类型不符/未知字段/多余 JSON 值都视为坏请求（400）。
// 业务层面的取值约束由各 handler 另行判断并返回 422。
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	defer r.Body.Close()
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"code":    "bad_json",
			"message": "request body is not valid JSON: " + err.Error(),
		})
		return false
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"code":    "bad_json",
			"message": "request body must contain a single JSON object",
		})
		return false
	}
	return true
}

// parseSKUNo 接受 s12 形式的编号，别的写法一律 404（商品或编号不存在排最前）。
func parseSKUNo(s string) (int, bool) {
	if !strings.HasPrefix(s, "s") {
		return 0, false
	}
	n, err := strconv.Atoi(s[1:])
	if err != nil || n < 1 {
		return 0, false
	}
	return n, true
}

// ---------- handler ----------

type Handler struct {
	store *Store
}

func NewHandler(store *Store) *Handler { return &Handler{store: store} }

func (h *Handler) Router() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /products", h.createProduct)
	mux.HandleFunc("GET /products/{id}/skus", h.listSKUs)
	mux.HandleFunc("PUT /products/{id}/skus/{no}/price", h.setPrice)
	mux.HandleFunc("POST /products/{id}/skus/{no}/stock", h.adjustStock)
	mux.HandleFunc("POST /products/{id}/dims/{dim}/values", h.addValue)
	mux.HandleFunc("DELETE /products/{id}/dims/{dim}/values/{value}", h.deleteValue)
	return mux
}

func (h *Handler) createProduct(w http.ResponseWriter, r *http.Request) {
	var in CreateProductInput
	if !decodeJSON(w, r, &in) {
		return
	}
	p, e := h.store.CreateProduct(in)
	if e != nil {
		writeAPIError(w, e)
		return
	}
	p.mu.RLock()
	views := make([]SKUView, 0, len(p.skus))
	for _, sk := range p.sortedSKUs() {
		views = append(views, p.view(sk))
	}
	p.mu.RUnlock()
	writeJSON(w, http.StatusCreated, map[string]any{
		"id":         p.ID,
		"base_cents": p.BaseCents,
		"dims":       p.Dims,
		"skus":       views,
	})
}

func (h *Handler) listSKUs(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	status := r.URL.Query().Get("status")
	views, e := h.store.ListSKUs(id, status)
	if e != nil {
		writeAPIError(w, e)
		return
	}
	writeJSON(w, http.StatusOK, views)
}

// priceBody 用 RawMessage 区分“字段缺省”（nil）与“显式 null”（内容为 "null"）。
type priceBody struct {
	FixedPriceCents json.RawMessage `json:"fixed_price_cents"`
}

func (h *Handler) setPrice(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	no, ok := parseSKUNo(r.PathValue("no"))
	if !ok {
		// 编号形态非法等价于编号不存在；商品不存在的 404 由 store 先判。
		if !h.store.ProductExists(id) {
			writeJSON(w, http.StatusNotFound, map[string]string{"code": "not_found", "message": "product not found"})
			return
		}
		writeJSON(w, http.StatusNotFound, map[string]string{"code": "not_found", "message": "sku not found"})
		return
	}
	var body priceBody
	if !decodeJSON(w, r, &body) {
		return
	}
	if len(body.FixedPriceCents) == 0 {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
			"code": "invalid_request", "message": "fixed_price_cents is required",
		})
		return
	}
	var fixed *int64
	if string(body.FixedPriceCents) != "null" {
		var v int64
		if err := json.Unmarshal(body.FixedPriceCents, &v); err != nil {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
				"code": "invalid_request", "message": "fixed_price_cents must be a non-negative integer or null",
			})
			return
		}
		if v < 0 {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
				"code": "invalid_request", "message": "fixed_price_cents must be >= 0 or null",
			})
			return
		}
		fixed = &v
	}
	view, e := h.store.SetFixedPrice(id, no, fixed)
	if e != nil {
		writeAPIError(w, e)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

type stockBody struct {
	Delta *int64 `json:"delta"`
}

func (h *Handler) adjustStock(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	no, ok := parseSKUNo(r.PathValue("no"))
	if !ok {
		if !h.store.ProductExists(id) {
			writeJSON(w, http.StatusNotFound, map[string]string{"code": "not_found", "message": "product not found"})
			return
		}
		writeJSON(w, http.StatusNotFound, map[string]string{"code": "not_found", "message": "sku not found"})
		return
	}
	var body stockBody
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.Delta == nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
			"code": "invalid_request", "message": "delta is required",
		})
		return
	}
	view, e := h.store.AdjustStock(id, no, *body.Delta)
	if e != nil {
		writeAPIError(w, e)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

type valueBody struct {
	Name           string `json:"name"`
	SurchargeCents int64  `json:"surcharge_cents"`
}

func (h *Handler) addValue(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	dim := r.PathValue("dim")
	var body valueBody
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.Name == "" {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
			"code": "invalid_request", "message": "name is required",
		})
		return
	}
	if body.SurchargeCents < 0 {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
			"code": "invalid_request", "message": "surcharge_cents must be >= 0",
		})
		return
	}
	res, e := h.store.AddValue(id, dim, body.Name, body.SurchargeCents)
	if e != nil {
		writeAPIError(w, e)
		return
	}
	writeJSON(w, http.StatusCreated, res)
}

func (h *Handler) deleteValue(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	dim := r.PathValue("dim")
	value := r.PathValue("value")
	var stockTo *string
	if raw := r.URL.Query().Get("stock_to"); raw != "" {
		stockTo = &raw
	}
	res, e := h.store.DeleteValue(id, dim, value, stockTo)
	if e != nil {
		writeAPIError(w, e)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
