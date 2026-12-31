package cdp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// LocatorKind identifies how a selector string is resolved in the DOM.
type LocatorKind string

const (
	LocatorCSS    LocatorKind = "css"
	LocatorRole   LocatorKind = "role"
	LocatorText   LocatorKind = "text"
	LocatorLabel  LocatorKind = "label"
	LocatorTestID LocatorKind = "testid"
)

// Locator represents a parsed CSS or semantic/accessible DOM locator.
type Locator struct {
	Raw   string
	Kind  LocatorKind
	Value string // CSS selector, ARIA role, text query, label query, or data-testid
	Name  string // Optional accessible name filter for role= locators
	Exact bool   // Exact trimmed match (case-sensitive for role/text/label when true)
}

const (
	defaultActionTimeout = 5 * time.Second
	stabilityDelayMS     = 25 // delay between each of the 3 stability samples (~50ms total)
)

// ParseLocator parses a selector string into a typed Locator.
// Supported semantic prefixes:
//   - role=<ariaRole> or role=<ariaRole>[name="..."] (supports single/double quotes, unquoted, and optional exact=true/false)
//   - text=<substring> or text="<exact>" / text='<exact>'
//   - label=<query> or label="<exact>" / label='<exact>'
//   - testid=<id> or testid="<id>" / testid='<id>'
//   - css=<selector> (explicit raw CSS)
//
// Any selector without one of these prefixes is treated as a raw CSS selector.
func ParseLocator(raw string) (Locator, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return Locator{}, fmt.Errorf("empty locator")
	}

	switch {
	case strings.HasPrefix(s, "css="):
		val := strings.TrimSpace(strings.TrimPrefix(s, "css="))
		if val == "" {
			return Locator{}, fmt.Errorf("invalid css locator %q: selector after css= is empty", raw)
		}
		return Locator{Raw: raw, Kind: LocatorCSS, Value: val}, nil

	case strings.HasPrefix(s, "testid="):
		val, _ := unquoteLocatorValue(strings.TrimPrefix(s, "testid="))
		if val == "" {
			return Locator{}, fmt.Errorf("invalid testid locator %q: id after testid= is empty", raw)
		}
		return Locator{Raw: raw, Kind: LocatorTestID, Value: val}, nil

	case strings.HasPrefix(s, "text="):
		val, quoted := unquoteLocatorValue(strings.TrimPrefix(s, "text="))
		if val == "" {
			return Locator{}, fmt.Errorf("invalid text locator %q: text after text= is empty", raw)
		}
		return Locator{Raw: raw, Kind: LocatorText, Value: val, Exact: quoted}, nil

	case strings.HasPrefix(s, "label="):
		val, quoted := unquoteLocatorValue(strings.TrimPrefix(s, "label="))
		if val == "" {
			return Locator{}, fmt.Errorf("invalid label locator %q: label after label= is empty", raw)
		}
		return Locator{Raw: raw, Kind: LocatorLabel, Value: val, Exact: quoted}, nil

	case strings.HasPrefix(s, "role="):
		return parseRoleLocator(raw, strings.TrimSpace(strings.TrimPrefix(s, "role=")))

	default:
		return Locator{Raw: raw, Kind: LocatorCSS, Value: raw}, nil
	}
}

func parseRoleLocator(raw, spec string) (Locator, error) {
	if spec == "" {
		return Locator{}, fmt.Errorf("invalid role locator %q: role name is empty", raw)
	}
	loc := Locator{Raw: raw, Kind: LocatorRole}

	bracketIdx := strings.IndexByte(spec, '[')
	if bracketIdx == -1 {
		loc.Value = strings.ToLower(strings.TrimSpace(spec))
		if loc.Value == "" {
			return Locator{}, fmt.Errorf("invalid role locator %q: role name is empty", raw)
		}
		if strings.ContainsAny(loc.Value, " \t\r\n") {
			return Locator{}, fmt.Errorf("invalid role locator %q: unexpected token in role name", raw)
		}
		return loc, nil
	}

	loc.Value = strings.ToLower(strings.TrimSpace(spec[:bracketIdx]))
	if loc.Value == "" {
		return Locator{}, fmt.Errorf("invalid role locator %q: role name is empty", raw)
	}
	if strings.ContainsAny(loc.Value, " \t\r\n") {
		return Locator{}, fmt.Errorf("invalid role locator %q: unexpected token in role name", raw)
	}

	rest := spec[bracketIdx:]
	for len(rest) > 0 {
		rest = strings.TrimSpace(rest)
		if rest == "" {
			break
		}
		if rest[0] != '[' {
			return Locator{}, fmt.Errorf("invalid role locator %q: unexpected token %q", raw, rest)
		}
		endIdx := findClosingBracket(rest)
		if endIdx == -1 {
			return Locator{}, fmt.Errorf("invalid role locator %q: unclosed '['", raw)
		}
		inner := strings.TrimSpace(rest[1:endIdx])
		rest = rest[endIdx+1:]
		if err := parseRoleAttrs(raw, inner, &loc); err != nil {
			return Locator{}, err
		}
	}
	return loc, nil
}

func findClosingBracket(s string) int {
	var quote byte
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if quote != 0 {
			if ch == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '"' || ch == '\'' {
			quote = ch
			continue
		}
		if ch == ']' {
			return i
		}
	}
	return -1
}

func parseRoleAttrs(raw, inner string, loc *Locator) error {
	i := 0
	for i < len(inner) {
		for i < len(inner) && (inner[i] == ' ' || inner[i] == '\t' || inner[i] == ',') {
			i++
		}
		if i >= len(inner) {
			break
		}
		keyStart := i
		for i < len(inner) && inner[i] != '=' && inner[i] != ' ' && inner[i] != '\t' && inner[i] != ',' {
			i++
		}
		key := strings.ToLower(strings.TrimSpace(inner[keyStart:i]))
		for i < len(inner) && (inner[i] == ' ' || inner[i] == '\t') {
			i++
		}

		var val string
		hasVal := false
		if i < len(inner) && inner[i] == '=' {
			hasVal = true
			i++
			for i < len(inner) && (inner[i] == ' ' || inner[i] == '\t') {
				i++
			}
			if i < len(inner) && (inner[i] == '"' || inner[i] == '\'') {
				q := inner[i]
				i++
				var b strings.Builder
				closed := false
				for i < len(inner) {
					if inner[i] == '\\' && i+1 < len(inner) {
						b.WriteByte(inner[i+1])
						i += 2
						continue
					}
					if inner[i] == q {
						i++
						closed = true
						break
					}
					b.WriteByte(inner[i])
					i++
				}
				if !closed {
					return fmt.Errorf("invalid role locator %q: unterminated quote in %s", raw, key)
				}
				val = b.String()
			} else {
				valStart := i
				for i < len(inner) && inner[i] != ' ' && inner[i] != '\t' && inner[i] != ',' {
					i++
				}
				val = strings.TrimSpace(inner[valStart:i])
			}
		}

		switch key {
		case "name":
			if !hasVal {
				return fmt.Errorf("invalid role locator %q: name attribute requires a value", raw)
			}
			loc.Name = val
		case "exact":
			if !hasVal {
				loc.Exact = true
			} else {
				switch strings.ToLower(val) {
				case "true", "1":
					loc.Exact = true
				case "false", "0":
					loc.Exact = false
				default:
					return fmt.Errorf("invalid role locator %q: exact must be true or false, got %q", raw, val)
				}
			}
		default:
			return fmt.Errorf("invalid role locator %q: unknown attribute %q (supported: name, exact)", raw, key)
		}
	}
	return nil
}

func unquoteLocatorValue(s string) (value string, quoted bool) {
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		q := s[0]
		inner := s[1 : len(s)-1]
		var b strings.Builder
		for i := 0; i < len(inner); i++ {
			if inner[i] == '\\' && i+1 < len(inner) && (inner[i+1] == q || inner[i+1] == '\\') {
				b.WriteByte(inner[i+1])
				i++
				continue
			}
			b.WriteByte(inner[i])
		}
		return b.String(), true
	}
	return strings.TrimSpace(s), false
}

// ResolveJS returns a JavaScript expression that evaluates to the first DOM Element
// matching loc (or null if no element matches).
func (l Locator) ResolveJS() string {
	locJSON, _ := json.Marshal(struct {
		Kind  LocatorKind `json:"kind"`
		Value string      `json:"value"`
		Name  string      `json:"name"`
		Exact bool        `json:"exact"`
	}{
		Kind:  l.Kind,
		Value: l.Value,
		Name:  l.Name,
		Exact: l.Exact,
	})
	return fmt.Sprintf(`(%s)(%s)`, locatorResolverJS, string(locJSON))
}

// locatorResolverJS is a self-contained pure-DOM locator resolver invoked as
// (locatorResolverJS)({ kind, value, name, exact }).
const locatorResolverJS = `function(loc) {
	const isVisible = (el) => {
		if (!el || el.nodeType !== 1) return false;
		const cs = getComputedStyle(el);
		if (cs.display === "none" || cs.visibility === "hidden") return false;
		for (let cur = el; cur && cur.nodeType === 1; cur = cur.parentElement) {
			if (parseFloat(getComputedStyle(cur).opacity || "1") === 0) return false;
		}
		const r = el.getBoundingClientRect();
		return r.width > 0 && r.height > 0;
	};
	const normText = (s) => (s || "").replace(/\s+/g, " ").trim();
	const getLabelText = (lbl) => {
		if (!lbl) return "";
		const clone = lbl.cloneNode(true);
		for (const ctrl of clone.querySelectorAll("input, select, textarea, button")) {
			ctrl.remove();
		}
		return normText(clone.textContent);
	};
	const getAccessibleName = (el) => {
		if (!el) return "";
		const ariaLabel = el.getAttribute("aria-label");
		if (ariaLabel && ariaLabel.trim()) return normText(ariaLabel);
		const labelledBy = el.getAttribute("aria-labelledby");
		if (labelledBy && labelledBy.trim()) {
			const parts = [];
			for (const id of labelledBy.trim().split(/\s+/)) {
				const ref = document.getElementById(id);
				if (ref) {
					const t = normText(ref.innerText || ref.textContent);
					if (t) parts.push(t);
				}
			}
			if (parts.length > 0) return parts.join(" ");
		}
		if (el.id) {
			try {
				const lbl = document.querySelector('label[for="' + CSS.escape(el.id) + '"]');
				if (lbl) {
					const t = getLabelText(lbl);
					if (t) return t;
				}
			} catch (_) {}
		}
		const wrapLabel = el.closest && el.closest("label");
		if (wrapLabel) {
			const t = getLabelText(wrapLabel);
			if (t) return t;
		}
		const placeholder = el.getAttribute("placeholder");
		if (placeholder && placeholder.trim()) return normText(placeholder);
		const title = el.getAttribute("title");
		if (title && title.trim()) return normText(title);
		const tag = el.tagName;
		if (tag === "INPUT") {
			const type = (el.getAttribute("type") || "text").toLowerCase();
			if (type === "button" || type === "submit" || type === "reset") {
				if (el.value && el.value.trim()) return normText(el.value);
			}
		}
		const inner = normText(el.innerText || el.textContent);
		if (inner) return inner;
		if (typeof el.value === "string" && el.value.trim()) return normText(el.value);
		return "";
	};
	const matchesName = (actual, target, exact) => {
		const a = normText(actual);
		const t = normText(target);
		if (exact) return a === t;
		return a.toLowerCase().includes(t.toLowerCase());
	};
	const matchesLabel = (actual, target, exact) => {
		const a = normText(actual);
		const t = normText(target);
		if (exact) return a === t;
		return a.toLowerCase().includes(t.toLowerCase());
	};

	if (loc.kind === "css") {
		return document.querySelector(loc.value);
	}
	if (loc.kind === "testid") {
		const esc = (typeof CSS !== "undefined" && CSS.escape) ? CSS.escape(loc.value) : loc.value.replace(/"/g, '\\"');
		return document.querySelector('[data-testid="' + esc + '"]');
	}
	if (loc.kind === "text") {
		const skip = { SCRIPT: 1, STYLE: 1, NOSCRIPT: 1, TEMPLATE: 1 };
		const target = normText(loc.value);
		const targetLower = target.toLowerCase();
		let best = null;
		let bestLen = Infinity;
		let bestDepth = -1;
		const all = document.body ? document.body.querySelectorAll("*") : [];
		for (let i = 0; i < all.length; i++) {
			const el = all[i];
			if (skip[el.tagName]) continue;
			if (!isVisible(el)) continue;
			const txt = normText(el.innerText || el.textContent);
			if (!txt) continue;
			const matched = loc.exact ? (txt === target) : txt.toLowerCase().includes(targetLower);
			if (!matched) continue;
			// Prefer smallest matching text; tie-break by deeper DOM node (leaf).
			let depth = 0;
			let cur = el;
			while (cur.parentElement) { depth++; cur = cur.parentElement; }
			if (txt.length < bestLen || (txt.length === bestLen && depth > bestDepth)) {
				best = el;
				bestLen = txt.length;
				bestDepth = depth;
			}
		}
		return best;
	}
	if (loc.kind === "label") {
		const labels = document.querySelectorAll("label");
		let exactHidden = null;
		let subVisible = null;
		let subHidden = null;
		const targetNorm = normText(loc.value);
		const targetLower = targetNorm.toLowerCase();
		const record = (ctrl, isExact) => {
			if (isVisible(ctrl)) {
				if (isExact) return ctrl;
				if (!subVisible) subVisible = ctrl;
			} else if (isExact) {
				if (!exactHidden) exactHidden = ctrl;
			} else if (!subHidden) {
				subHidden = ctrl;
			}
			return null;
		};
		const resolveLabelControl = (lbl) => {
			const forId = lbl.getAttribute("for");
			if (forId) {
				const byId = document.getElementById(forId);
				if (byId) return byId;
			}
			if (lbl.control) return lbl.control;
			return lbl.querySelector("input, textarea, select");
		};
		for (let i = 0; i < labels.length; i++) {
			const lbl = labels[i];
			const txt = getLabelText(lbl);
			if (!txt) continue;
			const ctrl = resolveLabelControl(lbl);
			if (!ctrl) continue;
			const txtNorm = normText(txt);
			const isExact = txtNorm.toLowerCase() === targetLower && (!loc.exact || txtNorm === targetNorm);
			if (isExact) {
				const hit = record(ctrl, true);
				if (hit) return hit;
			} else if (matchesLabel(txt, loc.value, loc.exact)) {
				record(ctrl, false);
			}
		}
		const controls = document.querySelectorAll('input, textarea, select, [role="textbox"], [role="combobox"], [role="checkbox"], [role="radio"]');
		for (let i = 0; i < controls.length; i++) {
			const el = controls[i];
			let matchedText = null;
			const ariaLabel = el.getAttribute("aria-label");
			if (ariaLabel && matchesLabel(ariaLabel, loc.value, loc.exact)) {
				matchedText = ariaLabel;
			}
			if (matchedText === null) {
				const labelledBy = el.getAttribute("aria-labelledby");
				if (labelledBy) {
					const parts = [];
					for (const id of labelledBy.trim().split(/\s+/)) {
						const ref = document.getElementById(id);
						if (ref) {
							const t = normText(ref.innerText || ref.textContent);
							if (t) parts.push(t);
						}
					}
					const joined = parts.join(" ");
					if (parts.length > 0 && matchesLabel(joined, loc.value, loc.exact)) {
						matchedText = joined;
					}
				}
			}
			if (matchedText === null) {
				const placeholder = el.getAttribute("placeholder");
				if (placeholder && matchesLabel(placeholder, loc.value, loc.exact)) {
					matchedText = placeholder;
				}
			}
			if (matchedText !== null) {
				const txtNorm = normText(matchedText);
				const isExact = txtNorm.toLowerCase() === targetLower && (!loc.exact || txtNorm === targetNorm);
				const hit = record(el, isExact);
				if (hit) return hit;
			}
		}
		return subVisible || exactHidden || subHidden || null;
	}
	if (loc.kind === "role") {
		const role = loc.value;
		const escRole = (typeof CSS !== "undefined" && CSS.escape) ? CSS.escape(role) : role.replace(/"/g, '\\"');
		const roleMap = {
			button: 'button, input[type="button"], input[type="submit"], input[type="reset"]',
			link: 'a[href]',
			textbox: 'input:not([type="hidden"]):not([type="checkbox"]):not([type="radio"]):not([type="button"]):not([type="submit"]):not([type="reset"]):not([type="file"]):not([type="image"]):not([type="range"]):not([type="color"]), textarea',
			checkbox: 'input[type="checkbox"]',
			radio: 'input[type="radio"]',
			combobox: 'select',
			heading: 'h1, h2, h3, h4, h5, h6',
			dialog: 'dialog',
			listitem: 'li'
		};
		const implicitSel = roleMap[role] || "";
		const query = implicitSel ? (implicitSel + ', [role="' + escRole + '"]') : ('[role="' + escRole + '"]');
		const candidates = document.querySelectorAll(query);
		if (!loc.name) {
			for (let i = 0; i < candidates.length; i++) {
				if (isVisible(candidates[i])) return candidates[i];
			}
			return candidates.length > 0 ? candidates[0] : null;
		}
		const targetNorm = normText(loc.name);
		const targetLower = targetNorm.toLowerCase();
		let exactHidden = null;
		let subVisible = null;
		let subHidden = null;
		for (let i = 0; i < candidates.length; i++) {
			const el = candidates[i];
			const name = getAccessibleName(el);
			if (!name) continue;
			if (loc.exact) {
				if (name === targetNorm) {
					if (isVisible(el)) return el;
					if (!exactHidden) exactHidden = el;
				}
			} else {
				if (name.toLowerCase() === targetLower) {
					if (isVisible(el)) return el;
					if (!exactHidden) exactHidden = el;
				} else if (matchesName(name, loc.name, false)) {
					if (isVisible(el)) {
						if (!subVisible) subVisible = el;
					} else if (!subHidden) {
						subHidden = el;
					}
				}
			}
		}
		return subVisible || exactHidden || subHidden || null;
	}
	return null;
}`

// describeElementJS is a tiny JS helper returning a compact descriptor like button#submit.primary.
const describeElementJS = `const describeEl = (el) => {
	if (!el) return "null";
	let desc = el.tagName ? el.tagName.toLowerCase() : String(el);
	if (el.id) desc += "#" + el.id;
	if (el.className && typeof el.className === "string") {
		const cls = el.className.trim().split(/\s+/).filter(Boolean).slice(0, 3);
		if (cls.length) desc += "." + cls.join(".");
	}
	return desc;
};`

// actionabilityResult is returned by actionability check JS evaluations.
type actionabilityResult struct {
	OK    bool    `json:"ok"`
	Error string  `json:"error"`
	X     float64 `json:"x"`
	Y     float64 `json:"y"`
}

// buildActionableJS wraps a locator resolution expression with:
//  1. Attached & visible check (non-zero rect, display != none, visibility != hidden, no ancestor opacity == 0)
//  2. Enabled check (!disabled, aria-disabled !== "true")
//  3. Stability check (bounding rect unchanged across 3 samples spanning ~50ms)
//  4. Unobstructed check (scrollIntoView center, elementFromPoint is self, descendant, or wrapping label)
//
// When all checks pass, it runs bodyJS with `el`, `rect`, `cx`, `cy` in scope.
func buildActionableJS(loc Locator, bodyJS string) string {
	return fmt.Sprintf(`(async () => {
		const el = %s;
		if (!el) return { ok: false, error: "element not found" };
		%s
		const cs = getComputedStyle(el);
		if (cs.display === "none" || cs.visibility === "hidden") {
			return { ok: false, error: "element hidden" };
		}
		for (let cur = el; cur && cur.nodeType === 1; cur = cur.parentElement) {
			if (parseFloat(getComputedStyle(cur).opacity || "1") === 0) {
				return { ok: false, error: "element hidden" };
			}
		}
		const r0 = el.getBoundingClientRect();
		if (r0.width === 0 || r0.height === 0) {
			return { ok: false, error: "element hidden (zero bounding box)" };
		}
		if (el.disabled === true || el.matches?.(":disabled") || el.getAttribute("aria-disabled") === "true") {
			return { ok: false, error: "element disabled" };
		}
		el.scrollIntoView({ block: "center", inline: "center" });
		const r1 = el.getBoundingClientRect();
		await new Promise(r => setTimeout(r, %d));
		const r2 = el.getBoundingClientRect();
		await new Promise(r => setTimeout(r, %d));
		const r3 = el.getBoundingClientRect();
		const moved = (a, b) => Math.abs(a.x - b.x) > 0.5 || Math.abs(a.y - b.y) > 0.5 || Math.abs(a.width - b.width) > 0.5 || Math.abs(a.height - b.height) > 0.5;
		if (moved(r1, r2) || moved(r1, r3)) {
			return { ok: false, error: "element still animating/unstable" };
		}
		if (r3.width === 0 || r3.height === 0) {
			return { ok: false, error: "element hidden (zero bounding box)" };
		}
		const cx = r3.left + r3.width / 2;
		const cy = r3.top + r3.height / 2;
		const hit = document.elementFromPoint(cx, cy);
		const isUnobstructed = hit && (hit === el || el.contains(hit) || (hit.tagName === "LABEL" && hit.contains(el)) || (el.closest && el.closest("label") && el.closest("label") === hit));
		if (!isUnobstructed) {
			return { ok: false, error: "element obscured by " + describeEl(hit) };
		}
		const rect = r3;
		%s
	})()`, loc.ResolveJS(), describeElementJS, stabilityDelayMS, stabilityDelayMS, bodyJS)
}

// waitAndAct polls an actionability-wrapped JS expression until it succeeds or ctx/defaultActionTimeout expires.
func (p *Page) waitAndAct(ctx context.Context, verb, selector string, bodyJS string) (actionabilityResult, error) {
	loc, err := ParseLocator(selector)
	if err != nil {
		return actionabilityResult{}, fmt.Errorf("%s %q: %w", verb, selector, err)
	}
	expr := buildActionableJS(loc, bodyJS)

	deadline := time.Now().Add(defaultActionTimeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}

	var lastErr string
	timeoutErr := func(cause error) error {
		if cause == nil {
			cause = ctx.Err()
		}
		if cause == nil {
			cause = context.DeadlineExceeded
		}
		if lastErr == "" {
			lastErr = "timed out waiting for element"
		}
		return fmt.Errorf("%s %q: %s: %w", verb, selector, lastErr, cause)
	}

	polls := 0
	for {
		rem := time.Until(deadline)
		if rem <= 0 {
			return actionabilityResult{}, timeoutErr(nil)
		}

		evalCtx, cancel := context.WithTimeout(ctx, rem)
		var res actionabilityResult
		evalErr := p.evalJSON(evalCtx, expr, &res)
		evalCtxErr := evalCtx.Err()
		cancel()

		if evalErr != nil {
			// Surface immediate JS syntax/eval errors (e.g. invalid CSS selector) without stalling.
			if strings.Contains(evalErr.Error(), "js evaluation error:") {
				return actionabilityResult{}, fmt.Errorf("%s %q: %w", verb, selector, evalErr)
			}
			if ctx.Err() != nil {
				return actionabilityResult{}, timeoutErr(ctx.Err())
			}
			if evalCtxErr != nil {
				return actionabilityResult{}, timeoutErr(evalCtxErr)
			}
			if lastErr == "" {
				lastErr = evalErr.Error()
			}
		} else if res.OK {
			return res, nil
		} else {
			lastErr = res.Error
		}

		if !time.Now().Before(deadline) {
			return actionabilityResult{}, timeoutErr(nil)
		}

		polls++
		interval := 15 * time.Millisecond
		if polls > 10 {
			interval = 50 * time.Millisecond
		} else if polls > 4 {
			interval = 30 * time.Millisecond
		}

		select {
		case <-time.After(interval):
		case <-ctx.Done():
			return actionabilityResult{}, timeoutErr(ctx.Err())
		}
	}
}
