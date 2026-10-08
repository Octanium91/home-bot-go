package web

import (
	"html/template"
	"net/http"
	"strconv"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// refreshEvery is how often a status page reloads itself (seconds).
const refreshEvery = 15

// page is the data of the one template.
type page struct {
	Lang       string
	Title      string
	Step       string
	Heading    string
	Paragraphs []string
	Error      string
	Notice     string
	Rows       []pageRow
	Form       string // "database", "token" or ""
	Refresh    int
	Footer     string
	Texts      map[string]string
	Langs      []pageLang
}

type pageRow struct{ Label, Value string }

type pageLang struct{ Code, Name string }

var pageTemplate = template.Must(template.New("page").Parse(`<!doctype html>
<html lang="{{.Lang}}">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
{{if .Refresh}}<meta http-equiv="refresh" content="{{.Refresh}}">{{end}}
<title>{{.Title}}</title>
<style>
body{font-family:system-ui,-apple-system,"Segoe UI",Roboto,sans-serif;margin:0;background:#f4f5f7;color:#1d2433}
main{max-width:34rem;margin:0 auto;padding:1.5rem 1rem 3rem}
h1{font-size:1.4rem;margin:0 0 1rem}
h2{font-size:1.15rem;margin:1.2rem 0 .6rem}
.card{background:#fff;border-radius:12px;padding:1rem 1.2rem;box-shadow:0 1px 3px rgba(0,0,0,.08)}
.step{color:#5b6475;font-size:.9rem;margin:0}
p{line-height:1.45}
table{width:100%;border-collapse:collapse}
th,td{text-align:left;padding:.45rem 0;border-bottom:1px solid #eceef2;vertical-align:top}
th{font-weight:500;color:#5b6475;width:45%}
form{margin:.8rem 0}
label{display:block;margin:.4rem 0}
input[type=password],input[type=text]{width:100%;box-sizing:border-box;padding:.6rem;border:1px solid #c9cdd6;border-radius:8px;font-size:1rem;margin-top:.3rem}
.check{display:flex;gap:.5rem;align-items:center}
button{background:#2f6fde;color:#fff;border:0;border-radius:8px;padding:.65rem 1.1rem;font-size:1rem;cursor:pointer;margin-top:.4rem}
.error{color:#b42318;background:#fef3f2;border-radius:8px;padding:.6rem .8rem}
.ok{color:#05603a;background:#ecfdf3;border-radius:8px;padding:.6rem .8rem}
.foot{color:#5b6475;font-size:.85rem;margin-top:1.4rem}
nav{margin-top:1rem;font-size:.85rem}
nav a{color:#5b6475;margin-right:.8rem}
</style>
</head>
<body>
<main>
<h1>🏠 {{.Title}}</h1>
<div class="card">
{{if .Step}}<p class="step">{{.Step}}</p>{{end}}
<h2>{{.Heading}}</h2>
{{range .Paragraphs}}<p>{{.}}</p>{{end}}
{{if .Error}}<p class="error">{{.Error}}</p>{{end}}
{{if .Notice}}<p class="ok">{{.Notice}}</p>{{end}}
{{if .Rows}}<table>{{range .Rows}}<tr><th>{{.Label}}</th><td>{{.Value}}</td></tr>{{end}}</table>{{end}}
{{if eq .Form "database"}}
<form method="post" action="/database">
<input type="hidden" name="lang" value="{{.Lang}}">
<input type="hidden" name="default" value="1">
<button type="submit">{{index .Texts "db_default"}}</button>
</form>
<form method="post" action="/database">
<input type="hidden" name="lang" value="{{.Lang}}">
<label>{{index .Texts "db_own"}}
<input type="password" name="url" autocomplete="off" placeholder="postgres://user:password@host:5432/homebot"></label>
<button type="submit">{{index .Texts "db_connect"}}</button>
</form>
{{end}}
{{if eq .Form "token"}}
<form method="post" action="/token">
<input type="hidden" name="lang" value="{{.Lang}}">
<label>{{index .Texts "token_label"}}
<input type="password" name="token" autocomplete="off" required placeholder="123456789:AA…"></label>
<label class="check"><input type="checkbox" name="web_off" value="1"> {{index .Texts "web_off"}}</label>
<button type="submit">{{index .Texts "save"}}</button>
</form>
{{end}}
</div>
{{if .Footer}}<p class="foot">{{.Footer}}</p>{{end}}
<nav>{{range .Langs}}<a href="/?lang={{.Code}}">{{.Name}}</a>{{end}}</nav>
</main>
</body>
</html>
`))

// base is the frame every page shares.
func (p *Panel) base(lang domain.Language) page {
	return page{
		Lang:  string(lang),
		Title: p.tr.T(lang, "web.title"),
		Langs: []pageLang{{"en", "English"}, {"uk", "Українська"}, {"ru", "Русский"}},
		Texts: map[string]string{},
	}
}

// render shows the page of the phase the bot is in, with errMsg (when not
// empty) under its form.
func (p *Panel) render(w http.ResponseWriter, r *http.Request, lang domain.Language, errMsg string) {
	t := func(id string, data ...map[string]any) string { return p.tr.T(lang, id, data...) }
	phase, _, zone := p.state()
	pg := p.base(lang)
	pg.Error = errMsg
	switch phase {
	case PhaseDatabase:
		pg.Step = t("web.step", map[string]any{"N": 1, "Of": 2})
		pg.Heading = t("web.db_title")
		pg.Paragraphs = []string{t("web.db_text")}
		pg.Form = "database"
		pg.Texts["db_default"] = t("web.db_default")
		pg.Texts["db_own"] = t("web.db_own")
		pg.Texts["db_connect"] = t("web.db_connect")
	case PhaseToken, PhaseTokenRefused:
		if phase == PhaseToken {
			pg.Step = t("web.step", map[string]any{"N": 2, "Of": 2})
			pg.Heading = t("web.token_title")
			pg.Paragraphs = []string{t("web.token_text"), t("web.token_once")}
		} else {
			pg.Heading = t("web.refused_title")
			pg.Paragraphs = []string{t("web.refused_text")}
		}
		pg.Form = "token"
		pg.Texts["token_label"] = t("web.token_label")
		pg.Texts["web_off"] = t("web.web_off")
		pg.Texts["save"] = t("web.save")
	default:
		pg.Refresh = refreshEvery
		pg.Heading = t("web.phase." + string(phase))
		pg.Rows = p.statusRows(r, lang, zone)
		pg.Footer = t("web.footer")
	}
	p.write(w, pg)
}

// statusRows are the lines of the status page.
func (p *Panel) statusRows(r *http.Request, lang domain.Language, zone *time.Location) []pageRow {
	t := func(id string, data ...map[string]any) string { return p.tr.T(lang, id, data...) }
	s := p.status(r.Context())
	var rows []pageRow
	if s.Telegram != "unknown" {
		v := t("web.telegram." + s.Telegram)
		if s.OfflineSince != nil {
			v = t("web.telegram.offline_since", map[string]any{"Since": when(*s.OfflineSince, zone)})
		}
		rows = append(rows, pageRow{t("web.row.telegram"), v})
	}
	if s.Database != "unknown" {
		rows = append(rows, pageRow{t("web.row.database"), t("web.database." + s.Database)})
	}
	if s.Inverters != nil {
		v := t("web.inverters_none")
		if s.Inverters.Total > 0 {
			v = t("web.inverters", map[string]any{"Answering": s.Inverters.Answering, "Total": s.Inverters.Total})
		}
		rows = append(rows, pageRow{t("web.row.inverters"), v})
	}
	if s.PhotosWaiting != nil {
		rows = append(rows, pageRow{t("web.row.photos"), strconv.Itoa(*s.PhotosWaiting)})
	}
	build := t("web.build_local")
	if s.Build != "local" {
		build = t("web.build", map[string]any{"Number": s.Build})
	}
	rows = append(rows, pageRow{t("web.row.build"), build}, pageRow{t("web.row.since"), when(s.StartedAt, zone)})
	return rows
}

// when renders a time of the status in zone.
func when(t time.Time, zone *time.Location) string {
	return t.In(zone).Format("2006-01-02 15:04")
}

// renderSaved tells that the token is stored: the bot starts, and where the
// set-up goes on.
func (p *Panel) renderSaved(w http.ResponseWriter, lang domain.Language, username string, checked, webOff bool) {
	t := func(id string, data ...map[string]any) string { return p.tr.T(lang, id, data...) }
	pg := p.base(lang)
	pg.Heading = t("web.saved_title")
	bot := t("web.saved_your_bot")
	if username != "" {
		bot = "@" + username
	}
	pg.Notice = t("web.saved_text", map[string]any{"Bot": bot})
	if !checked {
		pg.Paragraphs = append(pg.Paragraphs, t("web.saved_unchecked"))
	}
	if webOff {
		pg.Paragraphs = append(pg.Paragraphs, t("web.saved_web_off"))
	} else {
		pg.Footer = t("web.footer")
	}
	p.write(w, pg)
}

func (p *Panel) write(w http.ResponseWriter, pg page) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := pageTemplate.Execute(w, pg); err != nil {
		p.log().Warn("web: render a page", "err", err)
	}
}
