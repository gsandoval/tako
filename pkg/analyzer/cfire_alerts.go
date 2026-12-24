package analyzer

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

type pendingCfireAlert struct {
	resIdx      int
	pkgName     string
	pos         string
	expr        string
	channelArgs []string
}

var cfireAlertPresets = map[string]struct {
	ctor     string
	op       string
	reading  string
	subject  string
	hasValue bool
	valueArg int
	quantArg int
	queue    bool
}{
	"requests_erroring":   {ctor: "RequestsErroring", op: "above", reading: "error_rate", hasValue: true, valueArg: 1, quantArg: -1},
	"requests_slow":       {ctor: "RequestsSlow", op: "above", reading: "latency", hasValue: true, valueArg: 1, quantArg: 2},
	"queue_backlogged":    {ctor: "QueueBacklogged", op: "atleast", reading: "queue_depth", hasValue: true, valueArg: 1, quantArg: -1, queue: true},
	"queue_stalled":       {ctor: "QueueStalled", op: "above", reading: "queue_age", hasValue: true, valueArg: 1, quantArg: -1, queue: true},
	"cron_missed":         {ctor: "CronMissed", op: "absent", reading: "cron_missed", subject: "cron", quantArg: -1},
	"cron_failed":         {ctor: "CronFailed", op: "atleast", reading: "cron_failed", subject: "cron", hasValue: true, valueArg: 1, quantArg: -1},
	"job_failed":          {ctor: "JobFailed", op: "atleast", reading: "job_failed", subject: "job", hasValue: true, valueArg: 1, quantArg: -1},
	"service_at_capacity": {ctor: "ServiceAtCapacity", op: "above", reading: "at_capacity", quantArg: -1},
	"singleton_down":      {ctor: "SingletonDown", op: "below", reading: "singleton_down", subject: "singleton", quantArg: -1},
}

var cfireAlertRawOps = map[string]struct {
	ctor string
	op   string
}{
	"when_above":    {ctor: "WhenAbove", op: "above"},
	"when_below":    {ctor: "WhenBelow", op: "below"},
	"when_at_least": {ctor: "WhenAtLeast", op: "atleast"},
	"when_absent":   {ctor: "WhenAbsent", op: "absent"},
}

var cfireMetricMethods = map[string]string{
	"rate":       "rate",
	"count":      "count",
	"sum":        "sum",
	"mean":       "mean",
	"percentile": "percentile",
}

func resolveCfireAlerts(g *AppGraph, pending []pendingCfireAlert, errs *ErrorList) {
	for _, pa := range pending {
		cond, ok := parseCfireAlertCondition(g, pa.pkgName, pa.expr, pa.pos, errs)
		if !ok {
			continue
		}
		var channels []string
		for _, ch := range pa.channelArgs {
			ch = strings.TrimSpace(ch)
			if ch == "" {
				continue
			}
			if !strings.Contains(ch, ".") {
				ch = pa.pkgName + "." + ch
			}
			channels = append(channels, ch)
		}
		g.Resources[pa.resIdx].Condition = cond.Ctor
		g.Resources[pa.resIdx].Alert = cond
		g.Resources[pa.resIdx].Channels = channels
	}
}

func parseCfireAlertCondition(g *AppGraph, pkgName, expr, pos string, errs *ErrorList) (*AlertCondition, bool) {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		*errs = append(*errs, &Error{
			Pos:  pos,
			Msg:  "tako.alert requires a non-empty condition string",
			Rule: "alert-condition",
		})
		return nil, false
	}

	fn, rawArgs, ok := splitCfireCall(expr)
	if !ok {
		*errs = append(*errs, &Error{
			Pos:  pos,
			Msg:  fmt.Sprintf("invalid alert condition %q", expr),
			Rule: "alert-condition",
		})
		return nil, false
	}

	posArgs, kwArgs, ok := splitCfireAlertArgs(rawArgs, pos, errs)
	if !ok {
		return nil, false
	}

	if p, isPreset := cfireAlertPresets[fn]; isPreset {
		if len(posArgs) == 0 {
			*errs = append(*errs, &Error{
				Pos:  pos,
				Msg:  fmt.Sprintf("alert condition %q is missing target", expr),
				Rule: "alert-condition",
			})
			return nil, false
		}
		spec := &AlertCondition{
			Ctor:    p.ctor,
			Op:      p.op,
			Reading: p.reading,
		}
		kind, name, v := resolveCfireAlertSubject(g, pkgName, posArgs[0])
		if p.subject != "" {
			kind = p.subject
		}
		spec.SubjectKind, spec.SubjectName, spec.SubjectVar = kind, name, v

		if p.hasValue {
			if len(posArgs) <= p.valueArg {
				*errs = append(*errs, &Error{
					Pos:  pos,
					Msg:  fmt.Sprintf("alert condition %q is missing threshold value", expr),
					Rule: "alert-condition",
				})
				return nil, false
			}
			th, err := strconv.ParseFloat(posArgs[p.valueArg], 64)
			if err != nil {
				*errs = append(*errs, &Error{
					Pos:  pos,
					Msg:  fmt.Sprintf("invalid threshold %q in alert condition %q", posArgs[p.valueArg], expr),
					Rule: "alert-condition",
				})
				return nil, false
			}
			spec.Threshold = th
		}
		if p.quantArg >= 0 {
			if len(posArgs) <= p.quantArg {
				*errs = append(*errs, &Error{
					Pos:  pos,
					Msg:  fmt.Sprintf("alert condition %q is missing quantile", expr),
					Rule: "alert-condition",
				})
				return nil, false
			}
			q, err := strconv.ParseFloat(posArgs[p.quantArg], 64)
			if err != nil {
				*errs = append(*errs, &Error{
					Pos:  pos,
					Msg:  fmt.Sprintf("invalid quantile %q in alert condition %q", posArgs[p.quantArg], expr),
					Rule: "alert-condition",
				})
				return nil, false
			}
			spec.Quantile = q
		}
		if p.queue {
			spec.On = "live"
			if dl, ok := kwArgs["dead_letters"]; ok && strings.EqualFold(dl, "true") {
				spec.On = "dead"
			}
		}
		if !applyCfireAlertWindowKwargs(kwArgs, spec, pos, errs) {
			return nil, false
		}
		return spec, true
	}

	if raw, isRaw := cfireAlertRawOps[fn]; isRaw {
		if len(posArgs) == 0 {
			*errs = append(*errs, &Error{
				Pos:  pos,
				Msg:  fmt.Sprintf("alert condition %q is missing metric reading", expr),
				Rule: "alert-condition",
			})
			return nil, false
		}
		spec := &AlertCondition{
			Ctor: raw.ctor,
			Op:   raw.op,
		}
		if !parseCfireMetricReading(g, pkgName, posArgs[0], spec, pos, errs) {
			return nil, false
		}
		if spec.Op != "absent" {
			if len(posArgs) < 2 {
				*errs = append(*errs, &Error{
					Pos:  pos,
					Msg:  fmt.Sprintf("alert condition %q is missing threshold value", expr),
					Rule: "alert-condition",
				})
				return nil, false
			}
			th, err := strconv.ParseFloat(posArgs[1], 64)
			if err != nil {
				*errs = append(*errs, &Error{
					Pos:  pos,
					Msg:  fmt.Sprintf("invalid threshold %q in alert condition %q", posArgs[1], expr),
					Rule: "alert-condition",
				})
				return nil, false
			}
			spec.Threshold = th
		}
		if !applyCfireAlertWindowKwargs(kwArgs, spec, pos, errs) {
			return nil, false
		}
		return spec, true
	}

	*errs = append(*errs, &Error{
		Pos:  pos,
		Msg:  fmt.Sprintf("unknown alert condition %q", fn),
		Rule: "alert-condition",
	})
	return nil, false
}

func parseCfireMetricReading(g *AppGraph, pkgName, expr string, spec *AlertCondition, pos string, errs *ErrorList) bool {
	callName, mArgs, ok := splitCfireCall(expr)
	if !ok {
		*errs = append(*errs, &Error{
			Pos:  pos,
			Msg:  fmt.Sprintf("expected metric reading call (e.g. Metric.count()), got %q", expr),
			Rule: "alert-condition",
		})
		return false
	}
	dot := strings.LastIndex(callName, ".")
	if dot <= 0 {
		*errs = append(*errs, &Error{
			Pos:  pos,
			Msg:  fmt.Sprintf("expected metric reading call (e.g. Metric.count()), got %q", expr),
			Rule: "alert-condition",
		})
		return false
	}
	target := strings.TrimSpace(callName[:dot])
	method := strings.TrimSpace(callName[dot+1:])
	reading, ok := cfireMetricMethods[method]
	if !ok {
		*errs = append(*errs, &Error{
			Pos:  pos,
			Msg:  fmt.Sprintf("unknown metric reading method %q in %q", method, expr),
			Rule: "alert-condition",
		})
		return false
	}
	spec.Reading = reading
	if reading == "percentile" {
		q, err := strconv.ParseFloat(strings.TrimSpace(mArgs), 64)
		if err != nil {
			*errs = append(*errs, &Error{
				Pos:  pos,
				Msg:  fmt.Sprintf("invalid percentile quantile %q in %q", mArgs, expr),
				Rule: "alert-condition",
			})
			return false
		}
		spec.Quantile = q
	}
	spec.SubjectKind, spec.SubjectName, spec.SubjectVar = resolveCfireAlertSubject(g, pkgName, target)
	return true
}

func resolveCfireAlertSubject(g *AppGraph, pkgName, ident string) (kind, name, v string) {
	ident = strings.TrimSpace(ident)
	for _, r := range g.Resources {
		if r.Var == ident || (r.Package == pkgName && r.Var == ident) || r.Var == pkgName+"."+ident || r.Name == ident {
			rv := r.Var
			if rv != "" && !strings.Contains(rv, ".") && r.Package != "" {
				rv = r.Package + "." + rv
			}
			return r.Kind, r.Name, rv
		}
	}
	for _, h := range g.Handlers {
		if h.Var == ident || (h.Package != "" && h.Package+"."+h.Var == ident) || (h.Package == pkgName && h.Var == ident) {
			switch h.Kind {
			case "subscribe":
				return "subscriber", h.Binding, h.Var
			case "api", "page", "webhook":
				return "route", h.Route, h.Var
			default:
				return h.Kind, h.Binding, h.Var
			}
		}
	}
	return "service", ident, pkgName + "." + ident
}

func splitCfireCall(s string) (name, args string, ok bool) {
	open := strings.IndexByte(s, '(')
	close := strings.LastIndexByte(s, ')')
	if open <= 0 || close != len(s)-1 || close < open {
		return "", "", false
	}
	return strings.TrimSpace(s[:open]), s[open+1 : close], true
}

func splitCfireAlertArgs(raw, pos string, errs *ErrorList) ([]string, map[string]string, bool) {
	kw := map[string]string{}
	var posArgs []string
	var cur strings.Builder
	depth := 0
	flush := func() {
		tok := strings.TrimSpace(cur.String())
		cur.Reset()
		if tok == "" {
			return
		}
		if eq := strings.IndexByte(tok, '='); eq > 0 && !strings.ContainsAny(tok[:eq], "()") {
			k := strings.TrimSpace(tok[:eq])
			v := strings.TrimSpace(tok[eq+1:])
			kw[k] = v
		} else {
			posArgs = append(posArgs, tok)
		}
	}
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		switch ch {
		case '(':
			depth++
			cur.WriteByte(ch)
		case ')':
			depth--
			if depth < 0 {
				*errs = append(*errs, &Error{
					Pos:  pos,
					Msg:  fmt.Sprintf("unbalanced parentheses in alert condition args %q", raw),
					Rule: "alert-condition",
				})
				return nil, nil, false
			}
			cur.WriteByte(ch)
		case ',':
			if depth == 0 {
				flush()
				continue
			}
			cur.WriteByte(ch)
		default:
			cur.WriteByte(ch)
		}
	}
	flush()
	return posArgs, kw, true
}

func applyCfireAlertWindowKwargs(kw map[string]string, spec *AlertCondition, pos string, errs *ErrorList) bool {
	if rawFor, ok := kw["for"]; ok {
		d, err := time.ParseDuration(rawFor)
		if err != nil {
			*errs = append(*errs, &Error{
				Pos:  pos,
				Msg:  fmt.Sprintf("invalid alert for=%q duration: %v", rawFor, err),
				Rule: "window",
			})
			return false
		}
		spec.ForSeconds = int(d.Seconds())
	}
	if rawEvery, ok := kw["every"]; ok {
		d, err := time.ParseDuration(rawEvery)
		if err != nil {
			*errs = append(*errs, &Error{
				Pos:  pos,
				Msg:  fmt.Sprintf("invalid alert every=%q duration: %v", rawEvery, err),
				Rule: "window",
			})
			return false
		}
		spec.EverySeconds = int(d.Seconds())
	}
	return true
}
