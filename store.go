package main

import (
	"fmt"
	"sort"
	"strings"
	"sync"
)

// APIError 是领域层与接口层共用的错误类型：Status 决定 HTTP 状态码，
// Code 是机器可读的错误码，Message 给人看。
type APIError struct {
	Status int
	Code   string
	Msg    string
}

func (e *APIError) Error() string { return e.Msg }

func errf(status int, code, format string, args ...any) *APIError {
	return &APIError{Status: status, Code: code, Msg: fmt.Sprintf(format, args...)}
}

// Value 是某个维度下的一个取值，SurchargeCents 为该取值的加价（分）。
type Value struct {
	Name           string `json:"name"`
	SurchargeCents int64  `json:"surcharge_cents"`
}

// Dim 是一个规格维度，Values 有序，顺序决定组合排列与同伴取值。
type Dim struct {
	Name   string  `json:"name"`
	Values []Value `json:"values"`
}

// SKU 是一条可售/失效组合记录。记录永不删除：取值被删只把 Active 置 false，
// 库存与固定价原样保留，编号也不回收。
type SKU struct {
	No              int      `json:"no"`
	Combo           []string `json:"-"` // 与维度顺序平行的取值名
	Key             string   `json:"key"`
	Active          bool     `json:"active"`
	FixedPriceCents *int64   `json:"fixed_price_cents"`
	Stock           int64    `json:"stock"`
}

// Product 是商品聚合根。mu 保护该商品下的全部数据；
// skus 以组合 key 为索引，nextNo 是单调递增的编号游标，只增不减、不复用。
type Product struct {
	ID        string
	BaseCents int64
	Dims      []Dim

	mu     sync.RWMutex
	skus   map[string]*SKU
	nextNo int
}

// Store 是内存商品库，mu 只保护 products 映射本身；
// 单个商品的并发由 Product 自己的读写锁负责。
type Store struct {
	mu       sync.RWMutex
	products map[string]*Product
}

func NewStore() *Store {
	return &Store{products: map[string]*Product{}}
}

const maxCombinations = 12

// ---------- 纯函数辅助 ----------

// comboKey 按维度顺序生成 color=red|size=S 形式的稳定标识。
func comboKey(dims []Dim, combo []string) string {
	var b strings.Builder
	for i, v := range combo {
		if i > 0 {
			b.WriteByte('|')
		}
		b.WriteString(dims[i].Name)
		b.WriteByte('=')
		b.WriteString(v)
	}
	return b.String()
}

// allCombos 按“第一个维度变化最慢、取值按列表次序”枚举全部组合。
func allCombos(dims []Dim) [][]string {
	combos := [][]string{{}}
	for _, d := range dims {
		next := make([][]string, 0, len(combos)*len(d.Values))
		for _, c := range combos {
			for _, v := range d.Values {
				nc := make([]string, 0, len(c)+1)
				nc = append(nc, c...)
				nc = append(nc, v.Name)
				next = append(next, nc)
			}
		}
		combos = next
	}
	return combos
}

func countCombos(dims []Dim) int {
	n := 1
	for _, d := range dims {
		n *= len(d.Values)
	}
	return n
}

func (p *Product) isActive(s *SKU) bool {
	for i, vn := range s.Combo {
		ok := false
		for _, v := range p.Dims[i].Values {
			if v.Name == vn {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

// priceOf 计算生效价：固定价优先；无固定价且有效时为基础价加当前各取值加价；
// 失效且无固定价时返回 nil（序列化为 null）。
func (p *Product) priceOf(s *SKU) *int64 {
	if s.FixedPriceCents != nil {
		v := *s.FixedPriceCents
		return &v
	}
	if !s.Active {
		return nil
	}
	total := p.BaseCents
	for i, vn := range s.Combo {
		for _, v := range p.Dims[i].Values {
			if v.Name == vn {
				total += v.SurchargeCents
				break
			}
		}
	}
	v := total
	return &v
}

func (p *Product) findDim(name string) int {
	for i := range p.Dims {
		if p.Dims[i].Name == name {
			return i
		}
	}
	return -1
}

func valueIndex(d *Dim, name string) int {
	for i := range d.Values {
		if d.Values[i].Name == name {
			return i
		}
	}
	return -1
}

// sortedSKUs 按编号升序返回全部记录（含失效记录）。
func (p *Product) sortedSKUs() []*SKU {
	out := make([]*SKU, 0, len(p.skus))
	for _, s := range p.skus {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].No < out[j].No })
	return out
}

// ---------- 创建商品 ----------

type CreateProductInput struct {
	ID        string `json:"id"`
	BaseCents int64  `json:"base_cents"`
	Dims      []Dim  `json:"dims"`
}

func (s *Store) CreateProduct(in CreateProductInput) (*Product, *APIError) {
	// —— 输入校验（全部在任何写入之前）——
	if in.ID == "" {
		return nil, errf(422, "invalid_request", "id is required")
	}
	if in.BaseCents < 0 {
		return nil, errf(422, "invalid_request", "base_cents must be >= 0")
	}
	if len(in.Dims) < 1 || len(in.Dims) > 3 {
		return nil, errf(422, "invalid_request", "dims must contain 1 to 3 dimensions")
	}
	seenDim := map[string]bool{}
	for i := range in.Dims {
		d := &in.Dims[i]
		if d.Name == "" {
			return nil, errf(422, "invalid_request", "dim name is required")
		}
		if seenDim[d.Name] { // 名字区分大小写，原样比较
			return nil, errf(422, "invalid_request", "duplicate dim name: %s", d.Name)
		}
		seenDim[d.Name] = true
		if len(d.Values) == 0 {
			return nil, errf(422, "invalid_request", "dim %s must have at least one value", d.Name)
		}
		seenVal := map[string]bool{}
		for _, v := range d.Values {
			if v.Name == "" {
				return nil, errf(422, "invalid_request", "value name is required in dim %s", d.Name)
			}
			if v.SurchargeCents < 0 {
				return nil, errf(422, "invalid_request", "surcharge_cents must be >= 0")
			}
			if seenVal[v.Name] {
				return nil, errf(422, "invalid_request", "duplicate value name %s in dim %s", v.Name, d.Name)
			}
			seenVal[v.Name] = true
		}
	}
	if countCombos(in.Dims) > maxCombinations {
		return nil, errf(422, "sku_limit", "combination count exceeds %d", maxCombinations)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.products[in.ID]; ok {
		return nil, errf(409, "product_exists", "product %s already exists", in.ID)
	}

	p := &Product{
		ID:        in.ID,
		BaseCents: in.BaseCents,
		Dims:      in.Dims,
		skus:      map[string]*SKU{},
		nextNo:    1,
	}
	for _, combo := range allCombos(p.Dims) {
		s := &SKU{
			No:     p.nextNo,
			Combo:  combo,
			Key:    comboKey(p.Dims, combo),
			Active: true,
			Stock:  0,
		}
		p.nextNo++
		p.skus[s.Key] = s
	}
	s.products[p.ID] = p
	return p, nil
}

func (s *Store) getProduct(id string) (*Product, *APIError) {
	s.mu.RLock()
	p, ok := s.products[id]
	s.mu.RUnlock()
	if !ok {
		return nil, errf(404, "not_found", "product %s not found", id)
	}
	return p, nil
}

// ProductExists 是轻量存在性检查，供“编号形态非法但需先判商品 404”的路径使用。
func (s *Store) ProductExists(id string) bool {
	s.mu.RLock()
	_, ok := s.products[id]
	s.mu.RUnlock()
	return ok
}

func (p *Product) skuByNo(no int) (*SKU, *APIError) {
	for _, s := range p.skus {
		if s.No == no {
			return s, nil
		}
	}
	return nil, errf(404, "not_found", "sku s%d not found", no)
}

// ---------- 查询 SKU ----------

type SKUView struct {
	No              int    `json:"no"`
	Key             string `json:"key"`
	Active          bool   `json:"active"`
	PriceCents      *int64 `json:"price_cents"`
	FixedPriceCents *int64 `json:"fixed_price_cents"`
	Stock           int64  `json:"stock"`
}

func (p *Product) view(s *SKU) SKUView {
	return SKUView{
		No:              s.No,
		Key:             s.Key,
		Active:          s.Active,
		PriceCents:      p.priceOf(s),
		FixedPriceCents: s.FixedPriceCents,
		Stock:           s.Stock,
	}
}

// ListSKUs status 只允许 ""、"active"、"retired"。
func (s *Store) ListSKUs(id, status string) ([]SKUView, *APIError) {
	p, e := s.getProduct(id)
	if e != nil {
		return nil, e
	}
	if status != "" && status != "active" && status != "retired" {
		return nil, errf(422, "invalid_request", "status must be active or retired")
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]SKUView, 0)
	for _, sk := range p.sortedSKUs() {
		if status == "active" && !sk.Active {
			continue
		}
		if status == "retired" && sk.Active {
			continue
		}
		out = append(out, p.view(sk))
	}
	return out, nil
}

// ---------- 固定价 ----------

func (s *Store) SetFixedPrice(id string, no int, fixed *int64) (SKUView, *APIError) {
	p, e := s.getProduct(id)
	if e != nil {
		return SKUView{}, e
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	sk, e := p.skuByNo(no)
	if e != nil {
		return SKUView{}, e
	}
	// sku_retired 先于一切业务判断；404 已在最前面处理。
	if !sk.Active {
		return SKUView{}, errf(409, "sku_retired", "sku s%d is retired", no)
	}
	sk.FixedPriceCents = fixed // nil 表示取消固定价
	return p.view(sk), nil
}

// ---------- 库存 ----------

func (s *Store) AdjustStock(id string, no int, delta int64) (SKUView, *APIError) {
	p, e := s.getProduct(id)
	if e != nil {
		return SKUView{}, e
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	sk, e := p.skuByNo(no)
	if e != nil {
		return SKUView{}, e
	}
	// sku_retired 排在 insufficient_stock 之前。
	if !sk.Active {
		return SKUView{}, errf(409, "sku_retired", "sku s%d is retired", no)
	}
	if sk.Stock+delta < 0 {
		return SKUView{}, errf(409, "insufficient_stock", "sku s%d stock %d cannot apply delta %d", no, sk.Stock, delta)
	}
	sk.Stock += delta
	return p.view(sk), nil
}

// ---------- 加取值 ----------

type AddValueResult struct {
	Created []int `json:"created"`
	Revived []int `json:"revived"`
}

// AddValue 在指定维度末尾追加取值，并保证当前每个组合都有记录：
// 失效的旧组合沿用旧编号/固定价/库存恢复；新组合从 nextNo 续编号，
// 固定价向“同伴”组合继承。
func (s *Store) AddValue(id, dimName, valueName string, surcharge int64) (AddValueResult, *APIError) {
	p, e := s.getProduct(id)
	if e != nil {
		return AddValueResult{}, e
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	di := p.findDim(dimName)
	if di < 0 {
		return AddValueResult{}, errf(404, "not_found", "dim %s not found", dimName)
	}
	d := &p.Dims[di]
	// 查重先于组合数检查。
	if valueIndex(d, valueName) >= 0 {
		return AddValueResult{}, errf(409, "duplicate_value", "value %s already exists in dim %s", valueName, dimName)
	}
	// 模拟追加后的组合数：超限则什么都不写、不耗编号。
	d.Values = append(d.Values, Value{Name: valueName, SurchargeCents: surcharge})
	if countCombos(p.Dims) > maxCombinations {
		d.Values = d.Values[:len(d.Values)-1] // 回滚，保证 4xx 不留痕迹
		return AddValueResult{}, errf(422, "sku_limit", "combination count exceeds %d", maxCombinations)
	}

	res := AddValueResult{Created: []int{}, Revived: []int{}}
	// 全量枚举当前组合，挑出含新取值的那些（次序即第一个维度最慢的组合次序）。
	for _, combo := range allCombos(p.Dims) {
		if combo[di] != valueName {
			continue
		}
		key := comboKey(p.Dims, combo)
		if sk, ok := p.skus[key]; ok {
			// 旧记录：恢复有效，编号、固定价、库存原样保留。
			sk.Active = true
			res.Revived = append(res.Revived, sk.No)
			continue
		}
		// 新记录：编号接着分配过的最大编号往后排。
		sk := &SKU{
			No:     p.nextNo,
			Combo:  append([]string(nil), combo...),
			Key:    key,
			Active: true,
			Stock:  0,
		}
		p.nextNo++

		// 同伴：把该维度取值换成同维度最靠前、且不是新取值的那个。
		companion := append([]string(nil), combo...)
		companion[di] = p.Dims[di].Values[0].Name // 新取值在末尾，首位必不是它
		if csk, ok := p.skus[comboKey(p.Dims, companion)]; ok && csk.FixedPriceCents != nil {
			v := *csk.FixedPriceCents
			sk.FixedPriceCents = &v // 照抄固定价，新取值加价不再叠加
		}
		p.skus[key] = sk
		res.Created = append(res.Created, sk.No)
	}
	sort.Ints(res.Created)
	sort.Ints(res.Revived)
	return res, nil
}

// ---------- 删取值 ----------

type StockTransfer struct {
	From   int   `json:"from"`
	To     int   `json:"to"`
	Amount int64 `json:"amount"`
}

type DeleteValueResult struct {
	Retired   []int           `json:"retired"`
	Transfers []StockTransfer `json:"transfers"`
}

// DeleteValue 删除取值并让含该取值的记录全部失效；stockTo 非空时按规则迁移库存。
// 所有 4xx 判断都在任何状态变更之前完成。
func (s *Store) DeleteValue(id, dimName, valueName string, stockTo *string) (DeleteValueResult, *APIError) {
	p, e := s.getProduct(id)
	if e != nil {
		return DeleteValueResult{}, e
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	di := p.findDim(dimName)
	if di < 0 {
		return DeleteValueResult{}, errf(404, "not_found", "dim %s not found", dimName)
	}
	d := &p.Dims[di]
	vi := valueIndex(d, valueName)
	if vi < 0 {
		return DeleteValueResult{}, errf(404, "not_found", "value %s not found in dim %s", valueName, dimName)
	}
	if stockTo != nil {
		ti := valueIndex(d, *stockTo)
		if ti < 0 || ti == vi { // 必须是同维度另一个仍存在的取值
			return DeleteValueResult{}, errf(422, "invalid_request", "stock_to must be another existing value in dim %s", dimName)
		}
	}
	if len(d.Values) <= 1 {
		return DeleteValueResult{}, errf(409, "last_value", "dim %s has only one value", dimName)
	}

	// —— 校验通过，开始变更 ——
	res := DeleteValueResult{Retired: []int{}, Transfers: []StockTransfer{}}

	// 先只读规划全部迁移：目标记录在删除后仍有效才转，否则库存留在原记录。
	// 规划阶段不改任何库存，避免逐条改动影响后续判断。
	type move struct {
		from   *SKU
		to     *SKU
		amount int64
	}
	var moves []move
	if stockTo != nil {
		for _, sk := range p.sortedSKUs() {
			if sk.Combo[di] != valueName {
				continue
			}
			targetCombo := append([]string(nil), sk.Combo...)
			targetCombo[di] = *stockTo
			target, ok := p.skus[comboKey(p.Dims, targetCombo)]
			if !ok || !target.Active {
				continue // 目标失效（或不存在）：库存留在原处
			}
			if sk.Stock > 0 {
				moves = append(moves, move{from: sk, to: target, amount: sk.Stock})
			}
		}
	}
	// 统一应用迁移。
	for _, m := range moves {
		m.to.Stock += m.amount
		m.from.Stock = 0
		res.Transfers = append(res.Transfers, StockTransfer{From: m.from.No, To: m.to.No, Amount: m.amount})
	}

	// 删除取值，含该取值的记录一律失效，记录本身永不删除。
	d.Values = append(d.Values[:vi], d.Values[vi+1:]...)
	for _, sk := range p.skus {
		if sk.Combo[di] == valueName {
			sk.Active = false
			res.Retired = append(res.Retired, sk.No)
		}
	}
	sort.Ints(res.Retired)
	return res, nil
}
