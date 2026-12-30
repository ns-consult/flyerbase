package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

type multiplyAndAddEnv struct {
	t       *testing.T
	matcher *Matcher
	engine  *rules.Engine
	report  *firestore.Report
}

func multiplyAndAddImport(t *testing.T, body string) multiplyAndAddEnv {
	t.Helper()
	src := "rules_version = '2';\nservice firebase.storage {\n" + body + "\n}\n"
	return multiplyAndAddImportSource(t, src)
}

func multiplyAndAddImportSource(t *testing.T, src string) multiplyAndAddEnv {
	t.Helper()
	f, err := firestore.Parse(src)
	if err != nil {
		t.Fatalf("Parse: %v\n%s", err, src)
	}
	opts := firestore.DefaultOptions()
	opts.Source = "storage.rules"
	res, err := TranslateFile(f, opts)
	if err != nil {
		t.Fatalf("TranslateFile: %v\n%s", err, src)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatalf("WriteDir: %v", err)
	}
	return multiplyAndAddLoad(t, dir, res.Report)
}

func multiplyAndAddLoad(t *testing.T, dir string, report *firestore.Report) multiplyAndAddEnv {
	t.Helper()
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("rules.LoadDir: %v", err)
	}
	m, err := Load(dir)
	if err != nil {
		t.Fatalf("storage.Load: %v", err)
	}
	return multiplyAndAddEnv{t: t, matcher: m, engine: rules.New(rs), report: report}
}

func (e multiplyAndAddEnv) allow(action string, req Request) bool {
	e.t.Helper()
	if req.Time.IsZero() {
		req.Time = time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	}
	matches := e.matcher.Matches(req)
	var size int64
	ctype := "application/octet-stream"
	if req.Incoming != nil {
		size, ctype = req.Incoming.Size, req.Incoming.ContentType
	} else if req.Stored != nil {
		size, ctype = req.Stored.Size, req.Stored.ContentType
	}
	subj := rules.Ref{Type: "Guest", ID: "anonymous"}
	if auth, ok := req.Auth.(map[string]any); ok {
		uid, _ := auth["uid"].(string)
		if uid == "" {
			uid = "u"
		}
		subj = rules.Ref{Type: "User", ID: uid}
	}
	ctx, cancel := context.WithTimeout(e.t.Context(), 10*time.Second)
	defer cancel()
	dec, err := e.engine.Evaluate(ctx, rules.Request{
		Subject: subj,
		Action:  action,
		Resource: rules.Ref{
			Type:       "StorageObject",
			ID:         req.Name,
			Properties: map[string]any{"path": req.Name, "size": size, "contentType": ctype},
		},
		Context: map[string]any{"matches": matches},
	})
	if err != nil {
		e.t.Fatalf("Evaluate(%s %s): %v", action, req.Name, err)
	}
	return dec.Allow
}

func multiplyAndAddAuth(uid string, claims map[string]any) map[string]any {
	tok := maps.Clone(claims)
	if tok == nil {
		tok = map[string]any{}
	}
	return map[string]any{"uid": uid, "token": tok}
}

func multiplyAndAddWord(prefix string) string {
	const letters = "abcdefghijklmnopqrstuvwxyz"
	var b strings.Builder
	b.WriteString(prefix)
	for range 6 {
		b.WriteByte(letters[rand.IntN(len(letters))])
	}
	return b.String()
}

func TestMultiplyAndAddNumbersAndPrecedence(t *testing.T) {
	// Fresh random inputs per run so fixed answers cannot pass.
	a := int64(rand.IntN(17) + 11)   // [11, 27]
	b := int64(rand.IntN(7) + 4)     // [4, 10]
	c := int64(rand.IntN(5) + 3)     // [3, 7]
	d := int64(rand.IntN(3) + 2)     // [2, 4]
	k := int64(rand.IntN(4) + 2)     // [2, 5]
	base := int64(rand.IntN(9) + 13) // [13, 21]
	// Ensure (a * b) % c != a * (b % c) and (base % 11) % 3 != base % (11 % 3).
	modA, modB, modC := int64(3+rand.IntN(4)), int64(7+rand.IntN(3)), int64(5)
	for (modA*modB)%modC == modA*(modB%modC) {
		modB++
	}
	chainA, chainB, chainC := int64(20+rand.IntN(5)), int64(13), int64(4)
	for (chainA%chainB)%chainC == chainA%(chainB%chainC) {
		chainA++
	}

	bkt := multiplyAndAddWord("bkt")
	uid := multiplyAndAddWord("u")
	negDiv := -(b*c + d%c + 1) // negative dividend with non-zero remainder mod c

	type numCase struct {
		name  string
		cond  string
		allow bool
	}

	// Compare exact calculated results (and off-by-one neighbors) across all operators,
	// precedence levels, associativity, brackets, unary minus, floats, and 64-bit ints.
	cases := []numCase{
		// Classic upload size limits (whole and fractional).
		{"five_mb_below", "request.resource.size < 5 * 1024 * 1024", true},
		{"five_mb_exact", "request.resource.size == 5 * 1024 * 1024", false},
		{"frac_mb_exact", "1.5 * 1024 * 1024 == 1572864", true},
		{"frac_mb_float_eq", "1.5 * 1024 * 1024 == 1572864.0", true},
		{"frac_mb_not_off", "1.5 * 1024 * 1024 == 1572865", false},

		// Precedence: * and % before + and -.
		{"add_mul_prec", fmt.Sprintf("%d + %d * %d == %d", a, b, c, a+b*c), true},
		{"add_mul_wrong", fmt.Sprintf("%d + %d * %d == %d", a, b, c, (a+b)*c), false},
		{"sub_mul_prec", fmt.Sprintf("%d - %d * %d == %d", a*c, b, d, a*c-b*d), true},
		{"sub_mul_wrong", fmt.Sprintf("%d - %d * %d == %d", a*c, b, d, (a*c-b)*d), false},
		{"add_mod_prec", fmt.Sprintf("%d + %d %% %d == %d", a, base, c, a+base%c), true},
		{"add_mod_wrong", fmt.Sprintf("%d + %d %% %d == %d", a, base, c, (a+base)%c), (a + base%c) == (a+base)%c},
		{"sub_mod_prec", fmt.Sprintf("%d - %d %% %d == %d", a, base, c, a-base%c), true},

		// Left-to-right associativity of equal precedence operators.
		{"sub_sub_ltr", fmt.Sprintf("%d - %d - %d == %d", a, b, c, a-b-c), true},
		{"sub_sub_not_rtl", fmt.Sprintf("%d - %d - %d == %d", a, b, c, a-(b-c)), false},
		{"sub_add_ltr", fmt.Sprintf("%d - %d + %d == %d", a, b, c, a-b+c), true},
		{"sub_add_not_rtl", fmt.Sprintf("%d - %d + %d == %d", a, b, c, a-(b+c)), false},
		{"mod_mul_ltr", fmt.Sprintf("%d %% %d * %d == %d", chainA, chainB, d, (chainA%chainB)*d), true},
		{"mod_mul_not_rtl", fmt.Sprintf("%d %% %d * %d == %d", chainA, chainB, d, chainA%(chainB*d)), (chainA%chainB)*d == chainA%(chainB*d)},
		{"mul_mod_ltr", fmt.Sprintf("%d * %d %% %d == %d", modA, modB, modC, (modA*modB)%modC), true},
		{"mul_mod_not_rtl", fmt.Sprintf("%d * %d %% %d == %d", modA, modB, modC, modA*(modB%modC)), false},
		{"mod_mod_ltr", fmt.Sprintf("%d %% %d %% %d == %d", chainA, chainB, chainC, (chainA%chainB)%chainC), true},
		{"mod_mod_not_rtl", fmt.Sprintf("%d %% %d %% %d == %d", chainA, chainB, chainC, chainA%(chainB%chainC)), false},

		// Brackets override precedence and associativity.
		{"parens_mul", fmt.Sprintf("(%d + %d) * %d == %d", a, b, c, (a+b)*c), true},
		{"parens_sub", fmt.Sprintf("%d - (%d - %d) == %d", a, b, c, a-(b-c)), true},
		{"parens_sub_add", fmt.Sprintf("%d - (%d + %d) == %d", a, b, c, a-(b+c)), true},
		{"parens_mod", fmt.Sprintf("(%d + %d) %% %d == %d", a, base, c, (a+base)%c), true},
		{"parens_mul_mod", fmt.Sprintf("%d * (%d %% %d) == %d", modA, modB, modC, modA*(modB%modC)), true},
		{"parens_nested", fmt.Sprintf("((%d + %d) * (%d - %d)) %% %d == %d", a, b, base, d, c, ((a+b)*(base-d))%c), true},

		// Signed modulo: remainder has the sign of the dividend (truncated toward zero).
		{"neg_mod_pos_spec", "-7 % 3 == -1", true},
		{"neg_mod_pos_not_euclid", "-7 % 3 == 2", false},
		{"pos_mod_neg", "7 % -3 == 1", true},
		{"pos_mod_neg_not_euclid", "7 % -3 == -2", false},
		{"neg_mod_neg", "-7 % -3 == -1", true},
		{"dyn_neg_mod_pos", fmt.Sprintf("(-request.auth.token.posDiv) %% %d == %d", c, negDiv%c), true},
		{"dyn_pos_mod_neg", fmt.Sprintf("request.auth.token.posDiv %% -%d == %d", c, (-negDiv)%(-c)), true},
		{"dyn_neg_mod_neg", fmt.Sprintf("(-request.auth.token.posDiv) %% (-request.auth.token.c) == %d", negDiv%(-c)), true},
		{"zero_mod", fmt.Sprintf("0 %% %d == 0", c), true},
		{"float_mod_int", "5.5 % 2 == 1.5", true},
		{"float_mod_float", "5.5 % 2.0 == 1.5", true},
		{"neg_float_mod", "-5.5 % 2 == -1.5", true},
		{"pos_float_mod_neg", "5.5 % -2 == 1.5", true},
		{"neg_float_mod_neg", "-5.5 % -2 == -1.5", true},
		{"pos_float_mod_neg_float", "5.5 % -2.0 == 1.5", true},
		{"neg_float_mod_neg_float", "-5.5 % -2.0 == -1.5", true},
		{"int_mod_float", "7 % 2.5 == 2.0", true},
		{"float_mod_in_float_list", "(5.5 % 2) in [1.5]", true},
		{"float_mod_not_in_int_list", "(5.5 % 2) in [1]", false},
		{"float_mod_whole_in_float_list", "(6.0 % 4) in [2.0]", true},
		{"float_mod_whole_not_in_int_list", "(6.0 % 4) in [2]", false},
		{"int_mod_float_whole_in_float_list", "(6 % 4.0) in [2.0]", true},
		{"int_mod_float_whole_not_in_int_list", "(6 % 4.0) in [2]", false},

		// Unary minus on literals, dynamic values, expressions, and chained.
		{"unary_prec_add", fmt.Sprintf("-%d + %d == %d", b, a, -b+a), true},
		{"unary_prec_add_wrong", fmt.Sprintf("-%d + %d == %d", b, a, -(b + a)), false},
		{"unary_parens_add", fmt.Sprintf("-(%d + %d) == %d", b, a, -(b + a)), true},
		{"unary_parens_sub", fmt.Sprintf("-(%d - %d) == %d", a, b, b-a), true},
		{"unary_sub_chain", fmt.Sprintf("-%d - %d == -(%d + %d)", a, b, a, b), true},
		{"unary_double", fmt.Sprintf("--%d == %d", a, a), true},
		{"unary_triple", fmt.Sprintf("---%d == %d", a, -a), true},
		{"unary_in_add", fmt.Sprintf("%d + -%d == %d", a, b, a-b), true},
		{"unary_in_sub", fmt.Sprintf("%d - -%d == %d", a, b, a+b), true},
		{"unary_in_mul", fmt.Sprintf("-%d * -%d == %d", b, c, b*c), true},
		{"unary_req_size", fmt.Sprintf("-request.resource.size == %d", -(a * 1024)), true},
		{"unary_double_req_size", "--request.resource.size == request.resource.size", true},
		{"unary_res_size", fmt.Sprintf("-resource.size == %d", -(b * 1024)), true},
		{"unary_claim_int", fmt.Sprintf("-request.auth.token.c == %d", -c), true},
		{"unary_claim_float", "-request.auth.token.frac == -1.25", true},
		{"unary_expr", fmt.Sprintf("-(request.resource.size - resource.size) == %d", -((a - b) * 1024)), true},

		// Dynamic numbers from request.resource.size, resource.size, and claims (whole & fractional).
		{"sizes_sum", fmt.Sprintf("request.resource.size + resource.size == %d", (a+b)*1024), true},
		{"sizes_diff", fmt.Sprintf("request.resource.size - resource.size == %d", (a-b)*1024), true},
		{"sizes_mul_claim", fmt.Sprintf("resource.size * request.auth.token.k == %d", b*1024*k), true},
		{"sizes_mod_claim", fmt.Sprintf("request.resource.size %% request.auth.token.c == %d", (a*1024)%c), true},
		{"nested_claim_mb", fmt.Sprintf("request.auth.token.quota.mb * 1024 * 1024 == %d", k*1024*1024), true},
		{"frac_add", "request.auth.token.frac + 2.5 == 3.75", true},
		{"frac_sub", "request.auth.token.frac - 0.5 == 0.75", true},
		{"frac_mul_size", fmt.Sprintf("request.resource.size * 1.5 == %d", a*1024*3/2), true},
		{"int_plus_frac", fmt.Sprintf("request.auth.token.c + 0.5 == %g", float64(c)+0.5), true},
		{"frac_minus_int", fmt.Sprintf("request.auth.token.frac - %d == %g", d, 1.25-float64(d)), true},
		{"frac_claim_mb", "request.auth.token.quota.fracMB * 1024 * 1024 == 1572864", true},
		{"frac_neg_mul", "-1.5 * 4 == -6", true},

		// 64-bit integer precision beyond 2^53 (catches float64 shortcuts).
		{"big_add_exact", fmt.Sprintf("9007199254740992 + %d == %d", d, 9007199254740992+d), true},
		{"big_add_distinct", "9007199254740992 + 1 != 9007199254740992", true},
		{"big_sub_exact", "9007199254740993 - 1 == 9007199254740992", true},
		{"big_mod_exact", "9007199254740993 % 2 == 1", true},
		{"big_mul_exact", "3037000499 * 3037000499 == 9223372030926249001", true},
		{"big_claim_add", "request.auth.token.big + 1 == 9007199254740994", true},

		// Whole vs float result types preserved inside lists (same() distinguishes int and double).
		{"whole_add_in_int_list", fmt.Sprintf("(%d + %d) in [%d]", a, b, a+b), true},
		{"whole_add_not_in_float_list", fmt.Sprintf("(%d + %d) in [%d.0]", a, b, a+b), false},
		{"float_mul_in_float_list", "(1.5 * 2) in [3.0]", true},
		{"float_mul_not_in_int_list", "(1.5 * 2) in [3]", false},
		{"int_mul_float_in_float_list", "(2 * 1.5) in [3.0]", true},
		{"int_mul_float_not_in_int_list", "(2 * 1.5) in [3]", false},
		{"float_add_in_float_list", "(5.0 + 1) in [6.0]", true},
		{"float_add_not_in_int_list", "(5.0 + 1) in [6]", false},
		{"int_add_float_in_float_list", "(1 + 5.0) in [6.0]", true},
		{"int_add_float_not_in_int_list", "(1 + 5.0) in [6]", false},
		{"float_sub_in_float_list", "(5.0 - 1) in [4.0]", true},
		{"float_sub_not_in_int_list", "(5.0 - 1) in [4]", false},
		{"int_sub_float_in_float_list", "(5 - 1.0) in [4.0]", true},
		{"int_sub_float_not_in_int_list", "(5 - 1.0) in [4]", false},
		{"whole_mod_in_int_list", fmt.Sprintf("(%d %% %d) in [%d]", base, c, base%c), true},
		{"whole_mod_not_in_float_list", fmt.Sprintf("(%d %% %d) in [%d.0]", base, c, base%c), false},
		{"whole_unary_in_int_list", fmt.Sprintf("(-request.resource.size) in [%d]", -(a * 1024)), true},
		{"whole_unary_not_in_float_list", fmt.Sprintf("(-request.resource.size) in [%d.0]", -(a * 1024)), false},
		{"float_unary_in_float_list", "(-5.0) in [-5.0]", true},
		{"float_unary_not_in_int_list", "(-5.0) in [-5]", false},
		{"float_double_unary_in_float_list", "(-(-5.0)) in [5.0]", true},
		{"float_double_unary_not_in_int_list", "(-(-5.0)) in [5]", false},

		// Whole token claims (decoded as float64 from JSON) stay whole across all arithmetic ops.
		{"claim_mul_in_int_list", fmt.Sprintf("(request.auth.token.k * 1024) in [%d]", k*1024), true},
		{"claim_mul_not_in_float_list", fmt.Sprintf("(request.auth.token.k * 1024) in [%d.0]", k*1024), false},
		{"claim_add_in_int_list", fmt.Sprintf("(request.auth.token.c + %d) in [%d]", d, c+d), true},
		{"claim_add_not_in_float_list", fmt.Sprintf("(request.auth.token.c + %d) in [%d.0]", d, c+d), false},
		{"claim_sub_in_int_list", fmt.Sprintf("(request.auth.token.c - %d) in [%d]", d, c-d), true},
		{"claim_sub_not_in_float_list", fmt.Sprintf("(request.auth.token.c - %d) in [%d.0]", d, c-d), false},
		{"claim_mod_in_int_list", fmt.Sprintf("(request.auth.token.posDiv %% request.auth.token.c) in [%d]", (-negDiv)%c), true},
		{"claim_mod_not_in_float_list", fmt.Sprintf("(request.auth.token.posDiv %% request.auth.token.c) in [%d.0]", (-negDiv)%c), false},
		{"claim_unary_in_int_list", fmt.Sprintf("(-request.auth.token.c) in [%d]", -c), true},
		{"claim_unary_not_in_float_list", fmt.Sprintf("(-request.auth.token.c) in [%d.0]", -c), false},
		{"nested_claim_mul_in_int_list", fmt.Sprintf("(request.auth.token.quota.mb * 1024) in [%d]", k*1024), true},
		{"nested_claim_mul_not_in_float_list", fmt.Sprintf("(request.auth.token.quota.mb * 1024) in [%d.0]", k*1024), false},
		{"size_plus_claim_in_int_list", fmt.Sprintf("(request.resource.size + request.auth.token.k) in [%d]", a*1024+k), true},
		{"size_plus_claim_not_in_float_list", fmt.Sprintf("(request.resource.size + request.auth.token.k) in [%d.0]", a*1024+k), false},
		{"json_num_claim_mul_in_int_list", fmt.Sprintf("(request.auth.token.numStr * 2) in [%d]", k*2), true},
		{"json_num_claim_mul_not_in_float_list", fmt.Sprintf("(request.auth.token.numStr * 2) in [%d.0]", k*2), false},
		{"size_mul_in_int_list", fmt.Sprintf("(resource.size * 2) in [%d]", b*2048), true},
		{"size_mul_not_in_float_list", fmt.Sprintf("(resource.size * 2) in [%d.0]", b*2048), false},
		{"size_sub_in_int_list", fmt.Sprintf("(request.resource.size - resource.size) in [%d]", (a-b)*1024), true},
		{"size_sub_not_in_float_list", fmt.Sprintf("(request.resource.size - resource.size) in [%d.0]", (a-b)*1024), false},

		// Fractional claims yielding whole-valued results remain fractional (double), not whole.
		{"frac_claim_mul_in_float_list", "(request.auth.token.frac * 4) in [5.0]", true},
		{"frac_claim_mul_not_in_int_list", "(request.auth.token.frac * 4) in [5]", false},
		{"frac_claim_add_in_float_list", "(request.auth.token.frac + 0.75) in [2.0]", true},
		{"frac_claim_add_not_in_int_list", "(request.auth.token.frac + 0.75) in [2]", false},
		{"frac_claim_sub_in_float_list", "(request.auth.token.frac - 0.25) in [1.0]", true},
		{"frac_claim_sub_not_in_int_list", "(request.auth.token.frac - 0.25) in [1]", false},
		{"frac_claim_unary_in_float_list", "(-request.auth.token.frac) in [-1.25]", true},
		{"frac_zero_sub_in_float_list", "(1.5 - 1.5) in [0.0]", true},
		{"frac_zero_sub_not_in_int_list", "(1.5 - 1.5) in [0]", false},
		{"frac_json_num_mul_in_float_list", "(request.auth.token.fracNumStr * 4) in [5.0]", true},
		{"frac_json_num_mul_not_in_int_list", "(request.auth.token.fracNumStr * 4) in [5]", false},
	}

	var rulesBody strings.Builder
	rulesBody.WriteString("match /b/{bucket}/o {\n")
	for i, tc := range cases {
		fmt.Fprintf(&rulesBody, "  match /c%d/{file} { allow create: if %s; }\n", i, tc.cond)
	}
	rulesBody.WriteString("}")

	env := multiplyAndAddImport(t, rulesBody.String())
	if env.report.Allows != len(cases) || env.report.Translated != len(cases) || len(env.report.Issues) != 0 {
		t.Fatalf("expected all %d rules translated cleanly, got:\n%s", len(cases), env.report.Markdown())
	}

	auth := multiplyAndAddAuth(uid, map[string]any{
		"c":          float64(c),
		"k":          float64(k),
		"posDiv":     float64(-negDiv),
		"frac":       1.25,
		"big":        int64(9007199254740993),
		"numStr":     json.Number(strconv.FormatInt(k, 10)),
		"fracNumStr": json.Number("1.25"),
		"quota":      map[string]any{"mb": float64(k), "fracMB": 1.5},
	})

	for i, tc := range cases {
		name := fmt.Sprintf("c%d/f", i)
		req := Request{
			Bucket:   bkt,
			Name:     name,
			Auth:     auth,
			Stored:   &File{Size: b * 1024, ContentType: "text/plain", Name: name},
			Incoming: &File{Size: a * 1024, ContentType: "image/png", Name: name},
		}
		if got := env.allow("create", req); got != tc.allow {
			t.Errorf("%s (%s): allow = %v, want %v", tc.name, tc.cond, got, tc.allow)
		}
	}

	// Exact boundary check on 5 * 1024 * 1024, 1.5 * 1024 * 1024, and >2^53 File.Size precision.
	limEnv := multiplyAndAddImport(t, `match /b/{bucket}/o {
  match /five/{file} { allow create: if request.resource.size < 5 * 1024 * 1024; }
  match /onehalf/{file} { allow create: if request.resource.size < 1.5 * 1024 * 1024; }
  match /huge/{file} { allow create: if request.resource.size + 1 == 9007199254740993; }
}`)
	if limEnv.report.Translated != 3 || len(limEnv.report.Issues) != 0 {
		t.Fatalf("boundary rules failed to translate:\n%s", limEnv.report.Markdown())
	}
	for _, bc := range []struct {
		name  string
		size  int64
		allow bool
	}{
		{"five/ok", 5*1024*1024 - 1, true},
		{"five/at", 5 * 1024 * 1024, false},
		{"five/over", 5*1024*1024 + 1, false},
		{"onehalf/ok", 1572863, true},
		{"onehalf/at", 1572864, false},
		{"onehalf/over", 1572865, false},
		{"huge/exact", 9007199254740992, true},
		{"huge/off", 9007199254740993, false},
	} {
		req := Request{
			Bucket:   bkt,
			Name:     bc.name,
			Incoming: &File{Size: bc.size, ContentType: "application/octet-stream", Name: bc.name},
		}
		if got := limEnv.allow("create", req); got != bc.allow {
			t.Errorf("%s (size=%d): allow = %v, want %v", bc.name, bc.size, got, bc.allow)
		}
	}
}

func TestMultiplyAndAddTextConcat(t *testing.T) {
	bkt := multiplyAndAddWord("bkt")
	dir := multiplyAndAddWord("dir")
	file := multiplyAndAddWord("f") + ".png"
	uid := multiplyAndAddWord("uid")
	prefix := multiplyAndAddWord("pre") + "/"
	org := multiplyAndAddWord("org")
	ctype := "image/x-" + multiplyAndAddWord("ct")
	storedName := dir + "/" + file

	body := fmt.Sprintf(`match /b/{bucket}/o {
  match /images/{file} {
    allow create: if request.resource.name == 'images/' + file;
  }
  match /owners/{dir}/{file} {
    allow get: if dir == 'u_' + request.auth.uid;
    allow create: if request.resource.name == 'owners/' + dir + '/' + file && dir == 'u_' + request.auth.uid;
    allow delete: if !(request.auth.uid + '_u' == 'x');
  }
  match /parts/{dir}/{file} {
    allow create: if bucket + '/' + dir + '/' + file == '%s/' + '%s/' + '%s';
    allow get: if resource.name + '.bak' == 'parts/%s/%s.bak';
    allow delete: if 'ct:' + resource.contentType == 'ct:%s' && resource.contentType + ';v=1' == '%s;v=1';
  }
  match /incoming/{file} {
    allow create: if 'ct:' + request.resource.contentType == 'ct:%s';
  }
  match /claims/{file} {
    allow create: if request.auth.token.prefix + file == '%s' + file && request.auth.token.org.slug + '/' + file == '%s/' + '%s';
  }
  match /empty/{file} {
    allow get: if '' + file == file && file + '' == file && '' + '' == '';
  }
  match /order/{file} {
    allow get: if 'a' + 'b' < 'a' + 'c' && 'a' + 'b' != 'a' + 'B' && 'ä/' + file == 'ä/%s';
  }
  match /listok/{dir}/{file} {
    allow list: if dir + '/ok' == '%s/ok';
  }
  match /listfile/{dir}/{file} {
    allow list: if dir + '/' + file == '%s/%s';
    allow get: if dir + '/' + file == '%s/%s';
  }
  match /listneg/{dir}/{file} {
    allow list: if !(dir + '/' + file == '%s/%s');
  }
  match /listor/{dir}/{file} {
    allow list: if (dir + '/' + file == '%s/%s') || dir == '%s';
  }
  match /deep/{rest=**} {
    allow get: if 'p/' + rest == 'p/a';
    allow create: if !('p/' + rest == 'p/a');
    allow delete: if ('p/' + rest == 'p/a') || true;
  }
}`, bkt, dir, file, dir, file, ctype, ctype, ctype, prefix, org, file, file, dir, dir, file, dir, file, dir, file, dir, file, dir)

	env := multiplyAndAddImport(t, body)
	if env.report.Translated != env.report.Allows || len(env.report.Issues) != 0 {
		t.Fatalf("expected all text concat rules translated cleanly, got:\n%s", env.report.Markdown())
	}

	auth := multiplyAndAddAuth(uid, map[string]any{
		"prefix": prefix,
		"org":    map[string]any{"slug": org},
	})
	otherAuth := multiplyAndAddAuth(uid+"x", map[string]any{
		"prefix": prefix + "x",
		"org":    map[string]any{"slug": org + "x"},
	})

	// Rule literal + path wildcard.
	if !env.allow("create", Request{Bucket: bkt, Name: "images/" + file, Incoming: &File{Size: 1, ContentType: ctype, Name: "images/" + file}}) {
		t.Error("images/+file should allow matching request.resource.name")
	}
	if env.allow("create", Request{Bucket: bkt, Name: "images/" + file, Incoming: &File{Size: 1, ContentType: ctype, Name: "images/other"}}) {
		t.Error("images/+file should refuse mismatched request.resource.name")
	}

	// Literal + request.auth.uid (and unauthenticated guest error).
	ownerPath := "owners/u_" + uid + "/" + file
	if !env.allow("get", Request{Bucket: bkt, Name: ownerPath, Auth: auth, Stored: &File{Size: 1, ContentType: ctype, Name: ownerPath}}) {
		t.Error("'u_' + request.auth.uid should allow owner")
	}
	if env.allow("get", Request{Bucket: bkt, Name: ownerPath, Auth: otherAuth, Stored: &File{Size: 1, ContentType: ctype, Name: ownerPath}}) {
		t.Error("'u_' + request.auth.uid should refuse another user")
	}
	if env.allow("get", Request{Bucket: bkt, Name: ownerPath, Auth: nil, Stored: &File{Size: 1, ContentType: ctype, Name: ownerPath}}) {
		t.Error("'u_' + request.auth.uid should refuse guest")
	}
	if env.allow("delete", Request{Bucket: bkt, Name: ownerPath, Auth: nil, Stored: &File{Size: 1, ContentType: ctype, Name: ownerPath}}) {
		t.Error("!(request.auth.uid + '_u' == 'x') should refuse guest")
	}
	if !env.allow("delete", Request{Bucket: bkt, Name: ownerPath, Auth: auth, Stored: &File{Size: 1, ContentType: ctype, Name: ownerPath}}) {
		t.Error("!(request.auth.uid + '_u' == 'x') should allow signed-in user")
	}
	if !env.allow("create", Request{Bucket: bkt, Name: ownerPath, Auth: auth, Incoming: &File{Size: 1, ContentType: ctype, Name: ownerPath}}) {
		t.Error("chained 'owners/' + dir + '/' + file should allow")
	}

	// Bucket, path names, resource.name, resource.contentType, request.resource.contentType.
	partsPath := "parts/" + storedName
	if !env.allow("create", Request{Bucket: bkt, Name: partsPath, Incoming: &File{Size: 1, ContentType: ctype, Name: partsPath}}) {
		t.Error("bucket + '/' + dir + '/' + file should allow matching path")
	}
	if env.allow("create", Request{Bucket: bkt + "x", Name: partsPath, Incoming: &File{Size: 1, ContentType: ctype, Name: partsPath}}) {
		t.Error("bucket + '/' + dir + '/' + file should refuse wrong bucket")
	}
	if !env.allow("get", Request{Bucket: bkt, Name: partsPath, Stored: &File{Size: 1, ContentType: ctype, Name: partsPath}}) {
		t.Error("resource.name + '.bak' should allow")
	}
	if !env.allow("delete", Request{Bucket: bkt, Name: partsPath, Stored: &File{Size: 1, ContentType: ctype, Name: partsPath}}) {
		t.Error("'ct:' + resource.contentType should allow")
	}
	if env.allow("delete", Request{Bucket: bkt, Name: partsPath, Stored: &File{Size: 1, ContentType: "text/plain", Name: partsPath}}) {
		t.Error("'ct:' + resource.contentType should refuse wrong type")
	}
	if !env.allow("create", Request{Bucket: bkt, Name: "incoming/" + file, Incoming: &File{Size: 1, ContentType: ctype, Name: "incoming/" + file}}) {
		t.Error("'ct:' + request.resource.contentType should allow")
	}
	if env.allow("create", Request{Bucket: bkt, Name: "incoming/" + file, Incoming: &File{Size: 1, ContentType: "text/plain", Name: "incoming/" + file}}) {
		t.Error("'ct:' + request.resource.contentType should refuse wrong type")
	}

	// Claims (top-level and nested).
	if !env.allow("create", Request{Bucket: bkt, Name: "claims/" + file, Auth: auth, Incoming: &File{Size: 1, ContentType: ctype, Name: "claims/" + file}}) {
		t.Error("claim text concat should allow matching claims")
	}
	if env.allow("create", Request{Bucket: bkt, Name: "claims/" + file, Auth: otherAuth, Incoming: &File{Size: 1, ContentType: ctype, Name: "claims/" + file}}) {
		t.Error("claim text concat should refuse mismatched claims")
	}

	// Empty strings, ordering, case sensitivity, UTF-8.
	if !env.allow("get", Request{Bucket: bkt, Name: "empty/" + file}) {
		t.Error("empty string concat should allow")
	}
	if !env.allow("get", Request{Bucket: bkt, Name: "order/" + file}) {
		t.Error("ordered/UTF-8 text concat should allow")
	}
	if env.allow("get", Request{Bucket: bkt, Name: "order/other"}) {
		t.Error("UTF-8 text concat should refuse mismatched file")
	}

	// Listing: folder wildcard works, trailing file wildcard is an error (even under !), || still counts.
	if !env.allow("list", Request{Bucket: bkt, Name: "listok/" + storedName, Listing: true}) {
		t.Error("dir + '/ok' should allow listing when folder matches")
	}
	if env.allow("list", Request{Bucket: bkt, Name: "listok/other/" + file, Listing: true}) {
		t.Error("dir + '/ok' should refuse listing when folder differs")
	}
	if env.allow("list", Request{Bucket: bkt, Name: "listfile/" + storedName, Listing: true}) {
		t.Error("dir + '/' + file should refuse listing (file wildcard unknown)")
	}
	if !env.allow("get", Request{Bucket: bkt, Name: "listfile/" + storedName, Listing: false}) {
		t.Error("dir + '/' + file should allow get")
	}
	if env.allow("list", Request{Bucket: bkt, Name: "listneg/" + storedName, Listing: true}) {
		t.Error("!(dir + '/' + file == ...) should refuse listing")
	}
	if !env.allow("list", Request{Bucket: bkt, Name: "listor/" + storedName, Listing: true}) {
		t.Error("(dir + '/' + file == ...) || dir == ... should allow listing via ||")
	}

	// {rest=**} is a path, not text: + with a text is an error, also under !, and || true still allows.
	if env.allow("get", Request{Bucket: bkt, Name: "deep/a"}) {
		t.Error("'p/' + rest should be an error")
	}
	if env.allow("create", Request{Bucket: bkt, Name: "deep/a"}) {
		t.Error("!('p/' + rest == 'p/a') should be an error")
	}
	if !env.allow("delete", Request{Bucket: bkt, Name: "deep/a"}) {
		t.Error("('p/' + rest == 'p/a') || true should allow")
	}
}

func TestMultiplyAndAddWhereValuesStand(t *testing.T) {
	bkt := multiplyAndAddWord("bkt")
	dir := multiplyAndAddWord("dir")
	file := multiplyAndAddWord("file")
	uid := multiplyAndAddWord("uid")
	n := int64(rand.IntN(15) + 5)   // [5, 19]
	m := int64(rand.IntN(7) + 3)    // [3, 9]
	step := int64(rand.IntN(5) + 2) // [2, 6]

	body := fmt.Sprintf(`function scale(x, factor) {
  let doubled = x * 2;
  let adjusted = doubled + factor - 1;
  return adjusted;
}
function negateVal(x) {
  return -x;
}
function joinPath(a, b) {
  let sep = '/';
  return a + sep + b;
}
function lazyUnused(unusedArg) {
  let badZero = 1 %% 0;
  let badMix = 'a' + 1;
  let badOver = 9223372036854775807 + 1;
  return true;
}
function lazyOr(x) {
  let boom = x %% 0;
  return x > 0 || boom == 0;
}
match /b/{bucket}/o {
  match /cmp/{file} {
    allow create: if request.resource.size + %d <= resource.size * %d && request.resource.size * 2 > resource.size + %d;
  }
  match /list/{dir}/{file} {
    allow create: if (request.resource.size + 1) in [%d + 1, %d * 2 - 1]
                  && [request.resource.size - 1, request.resource.size + 1] == [%d - 1, %d + 1]
                  && (dir + '/' + file) in ['other', '%s/' + file]
                  && ('k_' + request.auth.uid) in request.auth.token.keysMap;
  }
  match /listerr/{file} {
    allow get: if 1 in [1, 1 + 'a'];
    allow create: if !(1 in [1, 1 %% 0]);
    allow delete: if (1 in [1, 1 %% 0]) || true;
  }
  match /fn/{dir}/{file} {
    function localCheck(sz, name) {
      let limit = scale(sz + %d, %d);
      let full = joinPath('fn/' + dir, file);
      return -scale(sz + %d, %d) == negateVal(limit) && limit == %d && name == full;
    }
    allow create: if localCheck(request.resource.size, request.resource.name);
  }
  match /lazy/{file} {
    allow get: if lazyUnused(1 %% 0) && lazyUnused('a' + 1) && lazyOr(request.auth.token.pos);
    allow create: if lazyOr(request.auth.token.zero);
  }
  match /date/{file} {
    allow get: if request.time >= timestamp.date(2000 + request.auth.token.yr, 2 * 3, 20 - 5)
               && request.time < timestamp.date(2000 + request.auth.token.yr, 2 * 3, 20 - 4);
  }
}`, step, m, step, n, n, n, n, dir, step, m, step, m, (n+step)*2+m-1)

	env := multiplyAndAddImport(t, body)
	if env.report.Translated != env.report.Allows || len(env.report.Issues) != 0 {
		t.Fatalf("expected all value-position rules translated cleanly, got:\n%s", env.report.Markdown())
	}

	auth := multiplyAndAddAuth(uid, map[string]any{
		"keysMap": map[string]any{"k_" + uid: true},
		"pos":     float64(3),
		"zero":    float64(0),
		"yr":      float64(26),
	})

	// Comparisons on both sides with resource.size and request.resource.size.
	if !env.allow("create", Request{
		Bucket:   bkt,
		Name:     "cmp/" + file,
		Stored:   &File{Size: n, ContentType: "text/plain", Name: "cmp/" + file},
		Incoming: &File{Size: n*m - step, ContentType: "text/plain", Name: "cmp/" + file},
	}) {
		t.Error("cmp should allow incoming at upper bound")
	}
	if env.allow("create", Request{
		Bucket:   bkt,
		Name:     "cmp/" + file,
		Stored:   &File{Size: n, ContentType: "text/plain", Name: "cmp/" + file},
		Incoming: &File{Size: n*m - step + 1, ContentType: "text/plain", Name: "cmp/" + file},
	}) {
		t.Error("cmp should refuse incoming above upper bound")
	}

	// List literals, in, list equality, and map key lookup with computed values.
	listPath := "list/" + dir + "/" + file
	if !env.allow("create", Request{
		Bucket:   bkt,
		Name:     listPath,
		Auth:     auth,
		Incoming: &File{Size: n, ContentType: "text/plain", Name: listPath},
	}) {
		t.Error("list/in/map-key with computed values should allow")
	}
	if env.allow("create", Request{
		Bucket:   bkt,
		Name:     listPath,
		Auth:     auth,
		Incoming: &File{Size: n + 1, ContentType: "text/plain", Name: listPath},
	}) {
		t.Error("list/in with non-matching computed size should refuse")
	}
	if env.allow("create", Request{
		Bucket:   bkt,
		Name:     listPath,
		Auth:     multiplyAndAddAuth(uid+"x", map[string]any{"keysMap": map[string]any{"k_" + uid: true}}),
		Incoming: &File{Size: n, ContentType: "text/plain", Name: listPath},
	}) {
		t.Error("map key lookup with mismatched computed key should refuse")
	}

	// Error element in list literal propagates error, also under !, and || true still allows.
	if env.allow("get", Request{Bucket: bkt, Name: "listerr/" + file}) {
		t.Error("list literal with error element should refuse")
	}
	if env.allow("create", Request{Bucket: bkt, Name: "listerr/" + file}) {
		t.Error("negated list literal with error element should refuse")
	}
	if !env.allow("delete", Request{Bucket: bkt, Name: "listerr/" + file}) {
		t.Error("list literal error || true should allow")
	}

	// Functions (service-level and nested match-level), computed args, chained lets.
	fnPath := "fn/" + dir + "/" + file
	if !env.allow("create", Request{
		Bucket:   bkt,
		Name:     fnPath,
		Incoming: &File{Size: n, ContentType: "text/plain", Name: fnPath},
	}) {
		t.Error("nested function with arithmetic, lets, and text concat should allow")
	}
	if env.allow("create", Request{
		Bucket:   bkt,
		Name:     fnPath,
		Incoming: &File{Size: n + 1, ContentType: "text/plain", Name: fnPath},
	}) {
		t.Error("nested function should refuse wrong size")
	}

	// Lazy let and lazy argument evaluation.
	if !env.allow("get", Request{Bucket: bkt, Name: "lazy/" + file, Auth: auth}) {
		t.Error("unused error args/lets and short-circuited let should allow")
	}
	if env.allow("create", Request{Bucket: bkt, Name: "lazy/" + file, Auth: auth}) {
		t.Error("evaluated error let should refuse")
	}

	// Arithmetic inside timestamp.date() arguments (including whole float64 claim).
	if !env.allow("get", Request{Bucket: bkt, Name: "date/" + file, Auth: auth, Time: time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)}) {
		t.Error("timestamp.date with arithmetic args should allow matching date")
	}
	if env.allow("get", Request{Bucket: bkt, Name: "date/" + file, Auth: auth, Time: time.Date(2026, 6, 16, 0, 0, 0, 0, time.UTC)}) {
		t.Error("timestamp.date with arithmetic args should refuse next day")
	}
}

func TestMultiplyAndAddErrorsAndOverflow(t *testing.T) {
	bkt := multiplyAndAddWord("bkt")
	uid := multiplyAndAddWord("uid")
	otherUID := uid + "x"
	file := multiplyAndAddWord("f")
	overStep := int64(rand.IntN(5) + 4) // [4, 8]
	ctype := "text/x-" + multiplyAndAddWord("t")

	// Every expression here is a runtime error in Firebase Rules.
	// None may let anyone in (plain, !=, or under !), while || still counts.
	errExprs := []struct {
		label string
		expr  string
	}{
		// Text with number, or text with non-+ operators.
		{"str_plus_int", "'a' + 1"},
		{"int_plus_str", "1 + 'a'"},
		{"str_plus_float", "'5' + 1.5"},
		{"float_plus_str", "1.5 + '5'"},
		{"path_plus_size", "file + request.resource.size"},
		{"size_plus_path", "request.resource.size + file"},
		{"claim_str_plus_num", "request.auth.token.str + request.auth.token.num"},
		{"str_sub_str", "'ab' - 'b'"},
		{"str_mul_int", "'a' * 3"},
		{"int_mul_str", "3 * 'a'"},
		{"str_mod_str", "'7' % '3'"},
		{"neg_str_lit", "-'5'"},
		{"neg_path_var", "-file"},
		{"neg_str_claim", "-request.auth.token.str"},

		// Missing values and null.
		{"missing_claim_add", "request.auth.token.missing + 1"},
		{"missing_claim_mul_zero", "request.auth.token.missing * 0"},
		{"zero_mul_missing_claim", "0 * request.auth.token.missing"},
		{"neg_missing_claim", "-request.auth.token.missing"},
		{"unknown_ident_add", "nope + 1"},
		{"null_plus_int", "null + 1"},
		{"int_plus_null", "1 + null"},
		{"null_plus_str", "null + 'a'"},
		{"str_plus_null", "'a' + null"},
		{"null_plus_null", "null + null"},
		{"null_sub_int", "null - 1"},
		{"int_sub_null", "1 - null"},
		{"null_mul_zero", "null * 0"},
		{"zero_mul_null", "0 * null"},
		{"null_mod_int", "null % 2"},
		{"int_mod_null", "2 % null"},
		{"neg_null", "-null"},
		{"claim_null_add", "request.auth.token.nul + 1"},
		{"str_plus_missing_claim", "'a' + request.auth.token.missing"},
		{"missing_claim_plus_str", "request.auth.token.missing + 'a'"},
		{"stored_size_when_null", "resource.size + 1"},
		{"stored_name_when_null", "resource.name + '/x'"},
		{"stored_ctype_when_null", "resource.contentType + '/x'"},

		// Booleans.
		{"true_plus_int", "true + 1"},
		{"int_plus_true", "1 + true"},
		{"false_plus_zero", "false + 0"},
		{"true_plus_true", "true + true"},
		{"true_plus_str", "true + 'a'"},
		{"str_plus_false", "'a' + false"},
		{"true_sub_false", "true - false"},
		{"int_sub_true", "1 - true"},
		{"true_mul_int", "true * 1"},
		{"int_mul_true", "1 * true"},
		{"false_mul_zero", "false * 0"},
		{"true_mod_int", "true % 1"},
		{"int_mod_true", "1 % true"},
		{"neg_true", "-true"},
		{"neg_false", "-false"},
		{"claim_bool_add", "request.auth.token.yes + 1"},

		// Lists.
		{"list_plus_list_int", "[1] + [2]"},
		{"list_plus_list_str", "['a'] + ['b']"},
		{"empty_list_plus_empty", "[] + []"},
		{"list_plus_int", "[1] + 1"},
		{"int_plus_list", "1 + [1]"},
		{"list_plus_str", "[1] + 'a'"},
		{"list_sub_list", "[1] - [1]"},
		{"int_sub_list", "1 - [1]"},
		{"list_mul_int", "[1] * 2"},
		{"int_mul_list", "1 * [1]"},
		{"list_mod_int", "[1] % 2"},
		{"int_mod_list", "1 % [1]"},
		{"neg_list", "-[1]"},
		{"claim_list_plus", "request.auth.token.list + [1]"},

		// Files, maps, and timestamps.
		{"file_plus_int", "request.resource + 1"},
		{"file_plus_str", "request.resource + 'a'"},
		{"neg_file", "-request.resource"},
		{"map_plus_int", "request.auth.token + 1"},
		{"neg_map", "-request.auth.token"},
		{"time_plus_int", "request.time + 1"},
		{"neg_time", "-request.time"},

		// Modulo by zero (whole and fractional zeros, static and dynamic).
		{"mod_zero_lit", "5 % 0"},
		{"zero_mod_zero", "0 % 0"},
		{"size_mod_zero", "request.resource.size % 0"},
		{"size_mod_claim_zero", "request.resource.size % request.auth.token.zero"},
		{"size_mod_computed_zero", "request.resource.size % (request.resource.size - request.resource.size)"},
		{"float_mod_float_zero", "5.0 % 0.0"},
		{"float_mod_int_zero", "5.0 % 0"},
		{"int_mod_float_zero", "5 % 0.0"},
		{"float_zero_mod_float_zero", "0.0 % 0.0"},
		{"float_mod_neg_zero", "5.5 % -0.0"},
		{"size_mod_float_zero", "request.resource.size % 0.0"},
		{"frac_claim_mod_zero", "request.auth.token.frac % 0"},
		{"frac_claim_mod_float_zero", "request.auth.token.frac % 0.0"},
		{"frac_claim_mod_claim_zero", "request.auth.token.frac % request.auth.token.zero"},
		{"size_mod_computed_float_zero", "request.resource.size % (1.5 - 1.5)"},
		{"zero_mul_err", "0 * (1 % 0)"},
		{"err_mul_zero", "(1 % 0) * 0"},
		{"neg_err", "-(1 % 0)"},
		{"not_zero_lit", "!0"},

		// 64-bit signed integer overflow (all arithmetic operations, static and dynamic).
		{"overflow_add_max", "9223372036854775807 + 1"},
		{"overflow_add_min", "(-9223372036854775807 - 1) + -1"},
		{"overflow_sub_min", "(-9223372036854775807 - 1) - 1"},
		{"overflow_sub_max", "9223372036854775807 - -1"},
		{"overflow_zero_sub_min", "0 - (-9223372036854775807 - 1)"},
		{"overflow_mul_max_two", "9223372036854775807 * 2"},
		{"overflow_mul_squares", "3037000500 * 3037000500"},
		{"overflow_mul_neg_pos", "-3037000500 * 3037000500"},
		{"overflow_mul_neg_neg", "-3037000500 * -3037000500"},
		{"overflow_mul_pow2", "4611686018427387904 * 2"},
		{"overflow_mul_min_neg1", "(-9223372036854775807 - 1) * -1"},
		{"overflow_mul_neg1_min", "-1 * (-9223372036854775807 - 1)"},
		{"overflow_mul_min_two", "(-9223372036854775807 - 1) * 2"},
		{"overflow_mul_min_neg2", "(-9223372036854775807 - 1) * -2"},
		{"overflow_neg_min_expr", "-(-9223372036854775807 - 1)"},
		{"overflow_neg_min_claim", "-request.auth.token.minInt"},
		{"overflow_dyn_add", "request.auth.token.nearMax + request.resource.size"},
		{"overflow_dyn_add_neg", "request.auth.token.nearMin + (-request.resource.size)"},
		{"overflow_dyn_sub", "request.auth.token.nearMin - request.resource.size"},
		{"overflow_dyn_sub_neg", "request.auth.token.nearMax - (-request.resource.size)"},
		{"overflow_dyn_mul", "request.auth.token.thirdMax * request.resource.size"},
		{"overflow_claim_float64_add", "9223372036854775807 + request.auth.token.one"},
		{"overflow_claim_float64_sub", "9223372036854775807 - (-request.auth.token.one)"},
		{"overflow_claim_float64_mul", "9223372036854775807 * request.auth.token.two"},
	}

	var body strings.Builder
	body.WriteString("match /b/{bucket}/o {\n")
	for i, tc := range errExprs {
		fmt.Fprintf(&body, "  match /e%d/{file} {\n", i)
		fmt.Fprintf(&body, "    allow get: if (%s) == 0;\n", tc.expr)
		fmt.Fprintf(&body, "    allow list: if (%s) != 0;\n", tc.expr)
		fmt.Fprintf(&body, "    allow create: if !((%s) == 0);\n", tc.expr)
		fmt.Fprintf(&body, "    allow delete: if ((%s) == 0) || request.auth.uid == '%s';\n", tc.expr, uid)
		body.WriteString("  }\n")
	}
	// Also test overflow wraparound checks (< 0 / > 0), true || err, !(false && err),
	// incoming == null, and guest auth == null with + and *.
	body.WriteString(`  match /wrap/{file} {
    allow get: if 9223372036854775807 + 1 < 0;
    allow list: if 9223372036854775807 + 1 > 0;
    allow create: if true || (9223372036854775807 + 1 == 0);
    allow delete: if !(false && (9223372036854775807 + 1 == 0));
  }
  match /nullreq/{file} {
    allow get: if request.resource.size * 2 < 10;
    allow list: if !(request.resource.size * 2 < 10);
    allow delete: if (request.resource.size * 2 < 10) || true;
  }
  match /bounds/{file} {
    allow get: if 9223372036854775807 + 0 == 9223372036854775807
               && 9223372036854775807 - 0 == 9223372036854775807
               && (-9223372036854775807 - 1) + 0 == (-9223372036854775807 - 1)
               && (-9223372036854775807 - 1) - 0 == (-9223372036854775807 - 1)
               && 9223372036854775807 + (-9223372036854775807 - 1) == -1
               && 9223372036854775806 + 1 == 9223372036854775807
               && (-9223372036854775807 - 1) < -9223372036854775807
               && (-1 - (-9223372036854775807 - 1)) == 9223372036854775807
               && -4611686018427387904 * 2 == (-9223372036854775807 - 1)
               && (-9223372036854775807 - 1) * 0 == 0
               && 0 * (-9223372036854775807 - 1) == 0
               && 0 * 9223372036854775807 == 0
               && (-9223372036854775807 - 1) * 1 == (-9223372036854775807 - 1)
               && 1 * (-9223372036854775807 - 1) == (-9223372036854775807 - 1)
               && 9223372036854775807 * -1 == -9223372036854775807
               && -1 * 9223372036854775807 == -9223372036854775807
               && -1 * 5 == -5
               && 5 * -1 == -5
               && 0 - 0 == 0
               && -(-9223372036854775807) == 9223372036854775807;
    allow create: if request.auth.token.nearMax + request.resource.size == 9223372036854775807
                  && request.auth.token.nearMin - request.resource.size == (-9223372036854775807 - 1)
                  && request.auth.token.thirdMax * 3 > 0;
  }
}`)

	env := multiplyAndAddImport(t, body.String())
	if env.report.Translated != env.report.Allows || len(env.report.Issues) != 0 {
		t.Fatalf("expected all error-semantics rules translated cleanly, got:\n%s", env.report.Markdown())
	}

	claims := map[string]any{
		"str":      multiplyAndAddWord("s"),
		"num":      float64(overStep),
		"nul":      nil,
		"yes":      true,
		"list":     []any{float64(overStep)},
		"zero":     float64(0),
		"one":      float64(1),
		"two":      float64(2),
		"frac":     1.25,
		"minInt":   int64(math.MinInt64),
		"nearMax":  math.MaxInt64 - (overStep - 1),
		"nearMin":  math.MinInt64 + (overStep - 1),
		"thirdMax": int64(math.MaxInt64 / 3),
	}
	auth := multiplyAndAddAuth(uid, claims)
	other := multiplyAndAddAuth(otherUID, claims)

	for i, tc := range errExprs {
		name := fmt.Sprintf("e%d/%s", i, file)
		req := Request{
			Bucket:   bkt,
			Name:     name,
			Auth:     auth,
			Stored:   nil, // triggers stored_size_when_null and stored_name_when_null
			Incoming: &File{Size: overStep, ContentType: ctype, Name: name},
		}
		if env.allow("get", req) {
			t.Errorf("%s (%s): == 0 allowed, want error/false", tc.label, tc.expr)
		}
		if env.allow("list", req) {
			t.Errorf("%s (%s): != 0 allowed, want error/false", tc.label, tc.expr)
		}
		if env.allow("create", req) {
			t.Errorf("%s (%s): !(== 0) allowed, want error/false", tc.label, tc.expr)
		}
		if !env.allow("delete", req) {
			t.Errorf("%s (%s): (== 0) || uid==%s refused owner, want allow", tc.label, tc.expr, uid)
		}
		reqOther := req
		reqOther.Auth = other
		if env.allow("delete", reqOther) {
			t.Errorf("%s (%s): (== 0) || uid==%s allowed non-owner, want refuse", tc.label, tc.expr, uid)
		}
	}

	// Overflow wraparound and short-circuiting.
	wrapReq := Request{Bucket: bkt, Name: "wrap/" + file, Auth: auth}
	if env.allow("get", wrapReq) {
		t.Error("MaxInt64 + 1 < 0 allowed (silent wraparound instead of overflow error)")
	}
	if env.allow("list", wrapReq) {
		t.Error("MaxInt64 + 1 > 0 allowed")
	}
	if !env.allow("create", wrapReq) {
		t.Error("true || (MaxInt64 + 1 == 0) should allow")
	}
	if !env.allow("delete", wrapReq) {
		t.Error("!(false && (MaxInt64 + 1 == 0)) should allow")
	}

	// Incoming == null on get/list/delete.
	nullReq := Request{Bucket: bkt, Name: "nullreq/" + file, Auth: auth, Incoming: nil}
	if env.allow("get", nullReq) {
		t.Error("request.resource.size * 2 < 10 should refuse when request.resource == null")
	}
	if env.allow("list", nullReq) {
		t.Error("!(request.resource.size * 2 < 10) should refuse when request.resource == null")
	}
	if !env.allow("delete", nullReq) {
		t.Error("(request.resource.size * 2 < 10) || true should allow when request.resource == null")
	}

	// Valid 64-bit boundary values must still succeed.
	if !env.allow("get", Request{Bucket: bkt, Name: "bounds/" + file, Auth: auth}) {
		t.Error("valid 64-bit boundary arithmetic should allow")
	}
	if !env.allow("create", Request{
		Bucket:   bkt,
		Name:     "bounds/" + file,
		Auth:     auth,
		Incoming: &File{Size: overStep - 1, ContentType: ctype, Name: "bounds/" + file},
	}) {
		t.Error("nearMax + (overStep-1) == MaxInt64 and nearMin - (overStep-1) == MinInt64 should allow")
	}
	if env.allow("create", Request{
		Bucket:   bkt,
		Name:     "bounds/" + file,
		Auth:     auth,
		Incoming: &File{Size: overStep, ContentType: ctype, Name: "bounds/" + file},
	}) {
		t.Error("nearMax + overStep overflows int64 and must refuse")
	}
}

func TestMultiplyAndAddDivisionUntranslated(t *testing.T) {
	bkt := multiplyAndAddWord("bkt")
	file := multiplyAndAddWord("f")

	// Line numbers (header adds 2 lines):
	// 3: function half(n) { return n / 2; }
	// 4: function letHalf(n) { let h = n / 2; return h; }
	// 5: match /b/{bucket}/o {
	// 6:   match /good/{file} ...
	// 7:   match /div1/{file} ...
	// 8:   match /div2/{file} ...
	// 9:   match /div3/{file} ...
	// 10:  match /div4/{file} ...
	// 11:  match /div5/{file} ...
	// 12:  match /div6/{file} ...
	// 13:  match /divfn/{file} ...
	// 14:  match /divlet/{file} ...
	// 15: }
	body := `function half(n) { return n / 2; }
function letHalf(n) { let h = n / 2; return h; }
match /b/{bucket}/o {
  match /good/{file} { allow create: if request.resource.size < 2 * 1024 + 5 - 1 && request.resource.size % 2 == 0 && request.resource.name == 'good/' + file; }
  match /div1/{file} { allow create: if request.resource.size < 10 / 2; }
  match /div2/{file} { allow create: if !(request.resource.size < 10 / 2); }
  match /div3/{file} { allow create: if true || request.resource.size < 10 / 2; }
  match /div4/{file} { allow create: if request.resource.size < (5 * 1024) / 2; }
  match /div5/{file} { allow create: if 10.0 / 2.0 == 5.0; }
  match /div6/{file} { allow create: if request.resource.size in [10 / 2]; }
  match /divfn/{file} { allow create: if request.resource.size < half(10); }
  match /divlet/{file} { allow create: if request.resource.size < letHalf(10); }
}`

	env := multiplyAndAddImport(t, body)
	r := env.report
	if r.Allows != 9 || r.Translated != 1 || r.Dropped+r.Partial != 8 {
		t.Fatalf("report mismatch (want 9 allows, 1 translated, 8 dropped/partial):\n%s", r.Markdown())
	}

	named := map[int]bool{}
	for _, issue := range r.Issues {
		if issue.Msg != "" {
			named[issue.Line] = true
		}
	}
	if named[6] {
		t.Errorf("good rule on line 6 must not be reported as an issue:\n%s", r.Markdown())
	}
	for _, line := range []int{7, 8, 9, 10, 11, 12} {
		if !named[line] {
			t.Errorf("expected report issue on line %d:\n%s", line, r.Markdown())
		}
	}
	if !named[13] && !named[3] {
		t.Errorf("expected report issue on line 13 (allow) or line 3 (function half):\n%s", r.Markdown())
	}
	if !named[14] && !named[4] {
		t.Errorf("expected report issue on line 14 (allow) or line 4 (function letHalf):\n%s", r.Markdown())
	}

	// Sibling rule without / works.
	if !env.allow("create", Request{Bucket: bkt, Name: "good/" + file, Incoming: &File{Size: 100, ContentType: "text/plain", Name: "good/" + file}}) {
		t.Error("sibling rule without / should allow")
	}
	if env.allow("create", Request{Bucket: bkt, Name: "good/" + file, Incoming: &File{Size: 101, ContentType: "text/plain", Name: "good/" + file}}) {
		t.Error("sibling rule without / should refuse odd size")
	}

	// Every rule with / refuses everyone, even under ! or true ||.
	for _, dir := range []string{"div1", "div2", "div3", "div4", "div5", "div6", "divfn", "divlet"} {
		name := dir + "/" + file
		if env.allow("create", Request{Bucket: bkt, Name: name, Incoming: &File{Size: 1, ContentType: "text/plain", Name: name}}) {
			t.Errorf("%s contains / and must let nobody in", dir)
		}
	}
}

// Frozen ruleset files exported before this change (origin/beta): four rules translated
// (including negative int/double literals, a function, and a let) and one with 5 * 1024 * 1024 dropped.
const multiplyAndAddEarlierSource = `rules_version = '2';
service firebase.storage {
  function okSize(f) {
    let n = f.size;
    return n < 10;
  }
  match /b/{bucket}/o {
    match /open/{file} {
      allow get: if true;
    }
    match /small/{file} {
      allow create: if request.resource.size < 10;
    }
    match /signed/{file} {
      allow get: if request.auth.token.delta > -5 && request.auth.token.frac > -1.5;
    }
    match /fn/{file} {
      allow create: if okSize(request.resource);
    }
    match /calc/{file} {
      allow create: if request.resource.size < 5 * 1024 * 1024;
    }
  }
}
`

const multiplyAndAddEarlierSchema = `// Generated by ` + "`flyerbase rules import`" + ` from storage.rules.

entity User;
entity Guest;
entity Agent;
entity Workload;
entity Folder in [Folder];
entity StorageObject in [Folder] = {
  "path": String,
  "size": Long,
  "contentType": String,
};

// matches are the match statements that cover the file and whose conditions hold, from paths.json.
type StorageContext = {
  "now": datetime,
  "matches"?: Set<String>,
};

action get, list, create, update, delete appliesTo {
  principal: [User, Guest, Agent, Workload],
  resource: [StorageObject],
  context: StorageContext,
};
`

const multiplyAndAddEarlierPolicies = `// Generated by ` + "`flyerbase rules import`" + ` from storage.rules.
// Edit the rules file and import again rather than editing this file.

// storage.rules:9 (match /b/{bucket}/o/open/{file}): allow get: if true
@id("st-L9")
permit (
  principal,
  action in [Action::"get"],
  resource is StorageObject
)
when {
  context has matches && context.matches.contains("b/{bucket}/o/open/{file}")
};

// storage.rules:12 (match /b/{bucket}/o/small/{file}): allow create: if request.resource.size < 10
@id("st-L12")
permit (
  principal,
  action in [Action::"create"],
  resource is StorageObject
)
when {
  context has matches && context.matches.contains("if f25bcb684e53dc2a0cb06519 b/{bucket}/o/small/{file}")
};

// storage.rules:15 (match /b/{bucket}/o/signed/{file}): allow get: if request.auth.token.delta > -5 && request.auth.token.frac > -1.5
@id("st-L15")
permit (
  principal,
  action in [Action::"get"],
  resource is StorageObject
)
when {
  context has matches && context.matches.contains("if a39d4451d164c5293636a000 b/{bucket}/o/signed/{file}")
};

// storage.rules:18 (match /b/{bucket}/o/fn/{file}): allow create: if okSize(request.resource)
@id("st-L18")
permit (
  principal,
  action in [Action::"create"],
  resource is StorageObject
)
when {
  context has matches && context.matches.contains("if bb14c7eef4839e101013acd1 b/{bucket}/o/fn/{file}")
};

// Firebase server SDKs bypass Security Rules; Flyerbase workloads do too.
@id("st-workloads")
permit (principal is Workload, action, resource);
`

const multiplyAndAddEarlierPaths = `{
  "version": 1,
  "source": "storage.rules",
  "service": "firebase.storage",
  "types": [],
  "matches": [
    "b/{bucket}/o/open/{file}"
  ],
  "conditions": [
    {
      "match": "b/{bucket}/o/signed/{file}",
      "if": {
        "op": "\u0026\u0026",
        "x": [
          {
            "op": "\u003e",
            "x": [
              {
                "op": "member",
                "text": "delta",
                "x": [
                  {
                    "op": "member",
                    "text": "token",
                    "x": [
                      {
                        "op": "auth"
                      }
                    ]
                  }
                ]
              },
              {
                "op": "int",
                "text": "-5"
              }
            ]
          },
          {
            "op": "\u003e",
            "x": [
              {
                "op": "member",
                "text": "frac",
                "x": [
                  {
                    "op": "member",
                    "text": "token",
                    "x": [
                      {
                        "op": "auth"
                      }
                    ]
                  }
                ]
              },
              {
                "op": "double",
                "text": "-1.5"
              }
            ]
          }
        ]
      }
    },
    {
      "match": "b/{bucket}/o/fn/{file}",
      "if": {
        "op": "call",
        "x": [
          {
            "op": "request.resource"
          }
        ]
      },
      "functions": [
        {
          "args": 1,
          "lets": [
            {
              "op": "member",
              "text": "size",
              "x": [
                {
                  "op": "arg"
                }
              ]
            }
          ],
          "return": {
            "op": "\u003c",
            "x": [
              {
                "op": "let"
              },
              {
                "op": "int",
                "text": "10"
              }
            ]
          }
        }
      ]
    },
    {
      "match": "b/{bucket}/o/small/{file}",
      "if": {
        "op": "\u003c",
        "x": [
          {
            "op": "member",
            "text": "size",
            "x": [
              {
                "op": "request.resource"
              }
            ]
          },
          {
            "op": "int",
            "text": "10"
          }
        ]
      }
    }
  ],
  "workloads": true,
  "token": null
}
`

func TestMultiplyAndAddEarlierRuleset(t *testing.T) {
	bkt := multiplyAndAddWord("bkt")
	file := multiplyAndAddWord("f")
	uid := multiplyAndAddWord("u")

	dir := t.TempDir()
	for name, content := range map[string]string{
		"schema.cedarschema": multiplyAndAddEarlierSchema,
		"policies.cedar":     multiplyAndAddEarlierPolicies,
		"paths.json":         multiplyAndAddEarlierPaths,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Loading the earlier ruleset without re-importing must preserve all existing decisions,
	// including condition key hashes, negative literals, functions, and the still-dropped calc rule.
	oldEnv := multiplyAndAddLoad(t, dir, nil)
	checkExisting := func(label string, env multiplyAndAddEnv) {
		if !env.allow("get", Request{Bucket: bkt, Name: "open/" + file}) {
			t.Errorf("%s: open rule should allow get", label)
		}
		if !env.allow("create", Request{Bucket: bkt, Name: "small/" + file, Incoming: &File{Size: 9, ContentType: "text/plain", Name: "small/" + file}}) {
			t.Errorf("%s: small rule should allow size 9", label)
		}
		if env.allow("create", Request{Bucket: bkt, Name: "small/" + file, Incoming: &File{Size: 10, ContentType: "text/plain", Name: "small/" + file}}) {
			t.Errorf("%s: small rule should refuse size 10", label)
		}
		if !env.allow("get", Request{Bucket: bkt, Name: "signed/" + file, Auth: multiplyAndAddAuth(uid, map[string]any{"delta": float64(-4), "frac": -1.25})}) {
			t.Errorf("%s: signed rule should allow delta=-4, frac=-1.25", label)
		}
		if env.allow("get", Request{Bucket: bkt, Name: "signed/" + file, Auth: multiplyAndAddAuth(uid, map[string]any{"delta": float64(-5), "frac": -1.25})}) {
			t.Errorf("%s: signed rule should refuse delta=-5", label)
		}
		if env.allow("get", Request{Bucket: bkt, Name: "signed/" + file, Auth: multiplyAndAddAuth(uid, map[string]any{"delta": float64(-4), "frac": -1.5})}) {
			t.Errorf("%s: signed rule should refuse frac=-1.5", label)
		}
		if !env.allow("create", Request{Bucket: bkt, Name: "fn/" + file, Incoming: &File{Size: 9, ContentType: "text/plain", Name: "fn/" + file}}) {
			t.Errorf("%s: fn rule should allow size 9", label)
		}
		if env.allow("create", Request{Bucket: bkt, Name: "fn/" + file, Incoming: &File{Size: 10, ContentType: "text/plain", Name: "fn/" + file}}) {
			t.Errorf("%s: fn rule should refuse size 10", label)
		}
	}

	checkExisting("earlier ruleset", oldEnv)
	if oldEnv.allow("create", Request{Bucket: bkt, Name: "calc/" + file, Incoming: &File{Size: 100, ContentType: "text/plain", Name: "calc/" + file}}) {
		t.Error("earlier ruleset should still refuse calc rule until imported again")
	}

	// Verify the old matcher still produces the exact legacy keys for existing conditions.
	gotKeys := oldEnv.matcher.Matches(Request{
		Bucket: bkt,
		Name:   "signed/" + file,
		Auth:   multiplyAndAddAuth(uid, map[string]any{"delta": float64(-4), "frac": -1.25}),
	})
	if !slices.Contains(gotKeys, "if a39d4451d164c5293636a000 b/{bucket}/o/signed/{file}") {
		t.Errorf("earlier ruleset condition key changed: got %v", gotKeys)
	}

	// Re-importing the same rules file now translates all 5 allows including 5 * 1024 * 1024.
	newEnv := multiplyAndAddImportSource(t, multiplyAndAddEarlierSource)
	if newEnv.report.Allows != 5 || newEnv.report.Translated != 5 || len(newEnv.report.Issues) != 0 {
		t.Fatalf("re-imported ruleset should translate all 5 allows cleanly:\n%s", newEnv.report.Markdown())
	}
	checkExisting("re-imported ruleset", newEnv)
	if !newEnv.allow("create", Request{Bucket: bkt, Name: "calc/" + file, Incoming: &File{Size: 5*1024*1024 - 1, ContentType: "text/plain", Name: "calc/" + file}}) {
		t.Error("re-imported calc rule should allow 5*1024*1024 - 1")
	}
	if newEnv.allow("create", Request{Bucket: bkt, Name: "calc/" + file, Incoming: &File{Size: 5 * 1024 * 1024, ContentType: "text/plain", Name: "calc/" + file}}) {
		t.Error("re-imported calc rule should refuse 5*1024*1024")
	}
	// Ensure json.Number claims also work seamlessly after re-import.
	if !newEnv.allow("get", Request{Bucket: bkt, Name: "signed/" + file, Auth: multiplyAndAddAuth(uid, map[string]any{"delta": json.Number("-4"), "frac": json.Number("-1.25")})}) {
		t.Error("re-imported signed rule should work with json.Number claims")
	}
}
