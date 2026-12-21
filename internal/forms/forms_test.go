package forms

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// contact builds the fields of a default-form submission from name, value
// pairs; fields not named are empty, as for a visitor who left them blank.
func contact(pairs ...string) []Field {
	values := map[string]string{}
	for i := 0; i < len(pairs); i += 2 {
		values[pairs[i]] = pairs[i+1]
	}
	return legacyFields(values["name"], values["email"], values["phone"], values["company"], values["message"])
}

// set replaces one field's value.
func set(s *Submission, name, value string) {
	fields := append([]Field(nil), s.Fields...)
	for i := range fields {
		if fields[i].Name == name {
			fields[i].Value = value
		}
	}
	s.Fields = fields
}

const inboxTOML = `
[destinations.inbox]
type = "telegram"
token_env = "TOKEN"
chat_id = "1"
`

// A quote form for one site, beside the default form every other site keeps.
const quoteTOML = inboxTOML + `
[[forms]]
sites = ["shop"]
honeypot = "fax"

[[forms.fields]]
name = "full_name"
label = "Customer"
role = "name"
required = true

[[forms.fields]]
name = "reply_to"
type = "email"
role = "email"
required = true

[[forms.fields]]
name = "budget"
type = "number"
min = 100
max = 50000

[[forms.fields]]
name = "plan"
one_of = ["starter", "team"]
required = true

[[forms.fields]]
name = "interests"
one_of = ["design", "build", "support"]
multiple = true

[[forms.fields]]
name = "order"
pattern = 'SO-[0-9]{4}'

[[forms.fields]]
name = "website"
type = "url"

[[forms.fields]]
name = "details"
role = "message"
max_length = 20

[[routes]]
name = "team"
when = { fields = { plan = "^team$" } }
to = ["inbox"]
stop = true

[[routes]]
to = ["inbox"]
`

func loadForms(t *testing.T, body string) Routing {
	t.Helper()
	t.Setenv("TOKEN", "secret")
	r, err := LoadRouting(writeRouting(t, body))
	if err != nil {
		t.Fatalf("LoadRouting: %v", err)
	}
	return r
}

// quoteServer serves the quote form for "shop" and the default form for
// "example".
func quoteServer(t *testing.T) (*Server, *Store, *recorder) {
	t.Helper()
	cfg := testConfig(t)
	cfg.Sites["shop"] = "https://shop.example"
	cfg.Routing = loadForms(t, quoteTOML)
	s, store, recorders := newTestServerWith(t, cfg)
	return s, store, recorders["inbox"]
}

var shopHeaders = map[string]string{"Origin": "https://shop.example", "Accept": "application/json"}

func validQuote() url.Values {
	return url.Values{
		"site": {"shop"}, "full_name": {"Ada Lovelace"}, "reply_to": {"Ada@Example.com"},
		"budget": {"2500"}, "plan": {"team"}, "interests": {"design", "support"},
		"order": {"SO-0042"}, "website": {"https://ada.example"},
		"details": {"An engine, please, and soon."},
	}
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) (status string, errs map[string]string) {
	t.Helper()
	var body struct {
		Status string            `json:"status"`
		Errors map[string]string `json:"errors"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("response %q: %v", rec.Body.String(), err)
	}
	return body.Status, body.Errors
}

func TestSiteFormAcceptsItsOwnFields(t *testing.T) {
	s, _, inbox := quoteServer(t)
	rec := postForm(s, validQuote(), shopHeaders)
	if status, _ := decode(t, rec); rec.Code != http.StatusOK || status != "sent" {
		t.Fatalf("valid quote: %d %s", rec.Code, rec.Body.String())
	}
	drain(t, s)
	got := inbox.deliveries()
	if len(got) != 1 {
		t.Fatalf("deliveries = %d, want 1", len(got))
	}
	sub := got[0].Submission
	want := map[string]string{
		"full_name": "Ada Lovelace",
		"reply_to":  "ada@example.com", // an email is lowercased
		"budget":    "2500",
		"plan":      "team",
		"interests": "design, support",      // every value of a multiple field
		"details":   "An engine, please, a", // shortened to max_length
	}
	for name, value := range want {
		if sub.Value(name) != value {
			t.Errorf("%s = %q, want %q", name, sub.Value(name), value)
		}
	}
	if len(sub.Fields) != 8 || sub.Fields[0].Label != "Customer" || sub.Fields[1].Label != "Reply to" {
		t.Fatalf("fields are not the form's, in order, with labels: %+v", sub.Fields)
	}

	text := formatText(sub)
	for _, line := range []string{"Customer: Ada Lovelace\n", "Budget: 2500\n", "Order: SO-0042\n", "Details: An engine, please, a\n"} {
		if !strings.Contains(text, line) {
			t.Errorf("chat text lacks %q:\n%s", line, text)
		}
	}
	if strings.Index(text, "Details:") < strings.Index(text, "Website:") {
		t.Errorf("the message field is not shown after the others:\n%s", text)
	}
}

func TestSiteFormRulesNameTheFieldTheyRefuse(t *testing.T) {
	s, store, _ := quoteServer(t)
	cases := []struct {
		name          string
		change        func(url.Values)
		field, reason string
	}{
		{"required field missing", func(v url.Values) { v.Del("full_name") }, "full_name", ErrRequired},
		{"required field blank", func(v url.Values) { v.Set("plan", "  ") }, "plan", ErrRequired},
		{"not an address", func(v url.Values) { v.Set("reply_to", "ada at example") }, "reply_to", ErrInvalid},
		{"not a number", func(v url.Values) { v.Set("budget", "lots") }, "budget", ErrInvalid},
		{"not a number: NaN", func(v url.Values) { v.Set("budget", "NaN") }, "budget", ErrInvalid},
		{"not a number: infinity", func(v url.Values) { v.Set("budget", "Inf") }, "budget", ErrInvalid},
		{"not a number: hexadecimal", func(v url.Values) { v.Set("budget", "0x1.2cp7") }, "budget", ErrInvalid},
		{"in range only before it is shortened", func(v url.Values) { v.Set("budget", strings.Repeat("0", 1003)+"150") }, "budget", ErrOutOfRange},
		{"below min", func(v url.Values) { v.Set("budget", "99") }, "budget", ErrOutOfRange},
		{"above max", func(v url.Values) { v.Set("budget", "50001") }, "budget", ErrOutOfRange},
		{"not offered", func(v url.Values) { v.Set("plan", "enterprise") }, "plan", ErrNotAllowed},
		{"one of several not offered", func(v url.Values) { v.Add("interests", "gossip") }, "interests", ErrNotAllowed},
		{"pattern must match the whole value", func(v url.Values) { v.Set("order", "SO-00421") }, "order", ErrInvalid},
		{"not a web address", func(v url.Values) { v.Set("website", "javascript:alert(1)") }, "website", ErrInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := validQuote()
			tc.change(v)
			rec := postForm(s, v, shopHeaders)
			status, errs := decode(t, rec)
			if rec.Code != http.StatusBadRequest || status != "invalid" || len(errs) != 1 || errs[tc.field] != tc.reason {
				t.Fatalf("got %d %s, want 400 invalid with %s: %s", rec.Code, rec.Body.String(), tc.field, tc.reason)
			}
		})
	}
	if n := mustCount(t, store, "shop", OutcomeInvalid); n != len(cases) {
		t.Fatalf("invalid attempts stored = %d, want %d", n, len(cases))
	}

	// Optional fields may be left out, and a second value is ignored unless
	// the field takes several.
	v := validQuote()
	for _, name := range []string{"budget", "interests", "order", "website", "details"} {
		v.Del(name)
	}
	v.Add("plan", "enterprise")
	if rec := postForm(s, v, shopHeaders); rec.Code != http.StatusOK {
		t.Fatalf("quote with optional fields left out: %d %s", rec.Code, rec.Body.String())
	}
}

func TestSiteFormLeavesOtherSitesOnTheDefaultForm(t *testing.T) {
	s, _, inbox := quoteServer(t)
	// The default form's fields mean nothing to the shop...
	rec := postForm(s, url.Values{"site": {"shop"}, "name": {"Ada"}, "email": {"ada@example.com"}}, shopHeaders)
	if _, errs := decode(t, rec); rec.Code != http.StatusBadRequest || errs["full_name"] != ErrRequired {
		t.Fatalf("shop accepted the default form's fields: %d %s", rec.Code, rec.Body.String())
	}
	// ...and the shop's honeypot is its own.
	v := validQuote()
	v.Set("fax", "555")
	if rec := postForm(s, v, shopHeaders); rec.Code != http.StatusOK {
		t.Fatalf("honeypot: %d %s", rec.Code, rec.Body.String())
	}
	v = validQuote()
	v.Set("company_website", "https://spam.example")
	if rec := postForm(s, v, shopHeaders); rec.Code != http.StatusOK {
		t.Fatalf("a field the shop does not declare was not ignored: %d", rec.Code)
	}
	// The other site is unchanged.
	rec = postForm(s, url.Values{"site": {"example"}, "name": {"Ada"}, "email": {"ada@example.com"}, "message": {"hi"}},
		withOrigin(map[string]string{"Accept": "application/json"}))
	if rec.Code != http.StatusOK {
		t.Fatalf("default form: %d %s", rec.Code, rec.Body.String())
	}
	drain(t, s)
	got := inbox.deliveries()
	if len(got) != 2 || got[0].Submission.Site != "shop" || got[1].Submission.Value("message") != "hi" {
		t.Fatalf("deliveries = %+v, want the shop's quote (not its honeypot) then the default form's", got)
	}
}

// Every value kept of a multiple field is one that passed the rules: values
// that do not fit in max_length are left off whole, never cut.
func TestMultipleFieldKeepsWholeValues(t *testing.T) {
	c := FieldConfig{Name: "tags", Multiple: true, MaxLength: 12, OneOf: []string{"alpha", "beta", "gamma"}}
	f := FormConfig{Fields: []FieldConfig{c}}
	if err := f.validate("test"); err != nil {
		t.Fatal(err)
	}
	fields, problems := f.read(url.Values{"tags": {" alpha ", "", "beta", "gamma"}})
	if len(problems) != 0 || fields[0].Value != "alpha, beta" {
		t.Fatalf("value %q, problems %v; want the two values that fit", fields[0].Value, problems)
	}
	if _, problems = f.read(url.Values{"tags": {"alpha", "delta"}}); problems["tags"] != ErrNotAllowed {
		t.Fatalf("problems %v, want the second value refused", problems)
	}
}

// A pattern cannot escape the anchors that make it match the whole value.
func TestPatternIsAnchoredAsWritten(t *testing.T) {
	f := FormConfig{Fields: []FieldConfig{{Name: "code", Pattern: `a)|(b`}}}
	if err := f.validate("test"); err == nil || !strings.Contains(err.Error(), "pattern:") {
		t.Fatalf("err = %v, want the unbalanced pattern refused", err)
	}
	f = FormConfig{Fields: []FieldConfig{{Name: "code", Pattern: `a|b`}}}
	if err := f.validate("test"); err != nil {
		t.Fatal(err)
	}
	if _, problems := f.read(url.Values{"code": {"ab"}}); problems["code"] != ErrInvalid {
		t.Fatalf("problems %v, want \"ab\" refused by a|b", problems)
	}
}

func TestNoJSVisitorIsSentBackWithoutFieldErrors(t *testing.T) {
	s, _, _ := quoteServer(t)
	v := validQuote()
	v.Del("plan")
	rec := postForm(s, v, map[string]string{"Origin": "https://shop.example"})
	if loc := rec.Header().Get("Location"); rec.Code != http.StatusSeeOther || loc != "https://shop.example/?contact=invalid" {
		t.Fatalf("got %d %q, want a redirect carrying only the status", rec.Code, loc)
	}
}

// The form a deployment gets without declaring one must keep the rules the
// endpoint had before forms were configurable.
func TestDefaultFormKeepsTheOriginalRules(t *testing.T) {
	s, store, recorders := newTestServerWith(t, testConfig(t))
	json := withOrigin(map[string]string{"Accept": "application/json"})
	for name, v := range map[string]url.Values{
		"one-letter name": {"site": {"example"}, "name": {"A"}, "email": {"ada@example.com"}},
		"no name":         {"site": {"example"}, "email": {"ada@example.com"}},
		"bad email":       {"site": {"example"}, "name": {"Ada"}, "email": {"ada@example"}},
		// What is validated is what is kept: an address whose "@" lies beyond
		// the length kept is not an address.
		"email valid only before it is shortened": {"site": {"example"}, "name": {"Ada"}, "email": {strings.Repeat("a", 330) + "@example.com"}},
		// A field sent twice is read as a browser sends it: the first value.
		"blank name before a second one": {"site": {"example"}, "name": {"", "Bob"}, "email": {"ada@example.com"}},
	} {
		if rec := postForm(s, v, json); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", name, rec.Code)
		}
	}
	long := strings.Repeat("x", 3000)
	rec := postForm(s, url.Values{
		"site": {"example"}, "name": {"  Ada  "}, "email": {" ADA@Example.COM "}, "phone": {long},
		"company": {long}, "message": {long}, "topic": {long}, "unknown": {"ignored"},
	}, json)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid submission: %d %s", rec.Code, rec.Body.String())
	}
	drain(t, s)
	sub := recorders["chat"].deliveries()[0].Submission
	lengths := map[string]int{"phone": 30, "company": 200, "message": 2000}
	for name, n := range lengths {
		if len(sub.Value(name)) != n {
			t.Errorf("%s kept %d characters, want %d", name, len(sub.Value(name)), n)
		}
	}
	if sub.Value("name") != "Ada" || sub.Value("email") != "ada@example.com" || len(sub.Topic) != 80 || len(sub.Fields) != 5 {
		t.Fatalf("submission = %+v", sub)
	}
	// The named columns stay filled, so the table reads as it always has.
	var name, email, fields string
	if err := store.db.QueryRow(`SELECT name, email, fields FROM submissions WHERE outcome = 'sent'`).Scan(&name, &email, &fields); err != nil {
		t.Fatal(err)
	}
	if name != "Ada" || email != "ada@example.com" || !strings.Contains(fields, `"name":"message"`) {
		t.Fatalf("stored row: name=%q email=%q fields=%s", name, email, fields)
	}
}

func TestOversizedRequestIsRefused(t *testing.T) {
	s, store := newTestServer(t)
	v := url.Values{"site": {"example"}, "name": {"Ada"}, "email": {"ada@example.com"}, "message": {strings.Repeat("x", maxBodyBytes)}}
	rec := postForm(s, v, withOrigin(nil))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", rec.Code)
	}
	if n := mustCount(t, store, "example", OutcomeSent) + mustCount(t, store, "example", OutcomeInvalid); n != 0 {
		t.Fatalf("an oversized request stored %d rows", n)
	}
}

func TestFormMistakesAreRejectedAtBoot(t *testing.T) {
	t.Setenv("TOKEN", "secret")
	field := func(body string) string { return "[[forms]]\n[[forms.fields]]\n" + body + "\n" }
	const route = "[[routes]]\nto = [\"inbox\"]\n"
	cases := []struct{ name, body, want string }{
		{"no fields", "[[forms]]\nsites = [\"a\"]\n", "declares no fields"},
		{"bad name", field(`name = "full name"`), "name must match"},
		{"control field", field(`name = "site"`), "read by the relay itself"},
		{"honeypot as field", field(`name = "company_website"`), "is the honeypot"},
		{"declared twice", field(`name = "a"`) + "[[forms.fields]]\nname = \"a\"\n", "declared twice"},
		{"unknown type", field("name = \"a\"\ntype = \"date\""), `unknown type "date"`},
		{"unknown role", field("name = \"a\"\nrole = \"subject\""), `unknown role "subject"`},
		{"role held twice", field("name = \"a\"\nrole = \"message\"") + "[[forms.fields]]\nname = \"b\"\nrole = \"message\"\n", "already held"},
		{"length over the limit", field("name = \"a\"\nmax_length = 10001"), "max_length must be between"},
		{"min above max length", field("name = \"a\"\nmin_length = 9\nmax_length = 3"), "min_length must be between"},
		{"range on text", field("name = \"a\"\nmin = 1"), "apply to type number"},
		{"bad pattern", field("name = \"a\"\npattern = \"(\""), "pattern:"},
		{"misspelled key", field("name = \"a\"\nrequire = true"), "unknown keys: forms.fields.require"},
		{"two defaults", field(`name = "a"`) + field(`name = "b"`), "only one can be the default"},
		{"site with two forms", "[[forms]]\nsites = [\"a\"]\n[[forms.fields]]\nname = \"x\"\n[[forms]]\nsites = [\"a\"]\n[[forms.fields]]\nname = \"y\"\n", `site "a" has two forms`},
		{"route on an undeclared field", inboxTOML + "[[routes]]\nto = [\"inbox\"]\nwhen = { fields = { budget = \"9\" } }\n" + route, `no form declares a field "budget"`},
		{"route on a replaced field", inboxTOML + field(`name = "subject"`) + "[[routes]]\nto = [\"inbox\"]\nwhen = { message = \"x\" }\n" + route, `no form declares a field "message"`},
		{"field with two conditions", inboxTOML + "[[routes]]\nto = [\"inbox\"]\nwhen = { message = \"x\", fields = { message = \"y\" } }\n" + route, `field "message" has two conditions`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadRouting(writeRouting(t, tc.body))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestFormSitesMustBeConfigured(t *testing.T) {
	t.Setenv("TOKEN", "secret")
	t.Setenv("FORMS_SITES", "example=https://example.com")
	t.Setenv("FORMS_CONFIG", writeRouting(t, quoteTOML))
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), `site "shop" is not in FORMS_SITES`) {
		t.Fatalf("err = %v, want the unknown site named", err)
	}
}

func TestRoutesSelectOnAnyField(t *testing.T) {
	r := loadForms(t, quoteTOML)
	fields := func(plan string) []Field {
		got, _ := r.form("shop").read(url.Values{"plan": {plan}})
		return got
	}
	team := Submission{Site: "shop", Fields: fields("team")}
	if _, routes := r.resolve(&team); len(routes) != 1 || routes[0] != "team" {
		t.Fatalf("team plan matched %v, want the team route alone", routes)
	}
	starter := Submission{Site: "shop", Fields: fields("starter")}
	if _, routes := r.resolve(&starter); len(routes) != 1 || routes[0] != "route-2" {
		t.Fatalf("starter plan matched %v, want the catch-all alone", routes)
	}
	// A submission from a form without the field does not match.
	other := Submission{Site: "example", Fields: contact("name", "team")}
	if _, routes := r.resolve(&other); len(routes) != 1 || routes[0] != "route-2" {
		t.Fatalf("a form without the field matched %v", routes)
	}
}

func TestSpamSignalsFollowRolesNotNames(t *testing.T) {
	r := loadForms(t, quoteTOML)
	v := validQuote()
	v.Set("full_name", "https://spam.example")
	v.Set("details", "www.a.example")
	v.Set("order", "SO-0001")
	fields, _ := r.form("shop").read(v)
	sub := Submission{Fields: fields, Origin: "https://shop.example", UserAgent: "Mozilla/5.0"}
	if score, signals := scoreSpam(sub, false); score != 65 || strings.Join(signals, ",") != "link,url_in_name" {
		t.Fatalf("score %d %v, want link and url_in_name from the fields holding those roles", score, signals)
	}
	// A web address in a field that asks for one is not a signal.
	fields, _ = r.form("shop").read(validQuote())
	sub.Fields = fields
	if score, signals := scoreSpam(sub, false); score != 0 {
		t.Fatalf("score %d %v for a clean quote", score, signals)
	}
}

// A form at every limit, filled to every limit, must still produce a message
// the chat accepts: a rejection is permanent.
func TestLargestFormFitsEveryChat(t *testing.T) {
	wide := func(n int) string { return strings.Repeat("\U0001F30D", n) }
	sub := Submission{Site: "example", Topic: wide(maxTopicLength), IP: wide(80), SpamScore: 100,
		SpamSignals: []string{SignalLink, SignalManyLinks, SignalMarkup, SignalURLInName, SignalNoOrigin, SignalNoUserAgent, SignalScriptedClient, SignalBurst}}
	for i := 0; i < maxFormFields; i++ {
		f := Field{Name: "f", Label: wide(200), Value: wide(maxFieldLength)}
		if i == 3 {
			f.Role = RoleMessage
		}
		sub.Fields = append(sub.Fields, f)
	}
	if n := units(formatText(sub)); n > telegramLimit {
		t.Errorf("telegram text is %d units, limit %d", n, telegramLimit)
	}
	if n := units(discordMessage(sub)); n > discordLimit {
		t.Errorf("discord message is %d units, limit %d", n, discordLimit)
	}

	// A long form narrows its other fields before it gives up the message.
	sub = Submission{Site: "example", Topic: "contact"}
	for i := 0; i < 24; i++ {
		sub.Fields = append(sub.Fields, Field{Name: "f", Label: "Question", Value: strings.Repeat("a", 500)})
	}
	sub.Fields = append(sub.Fields, Field{Name: "m", Label: "Message", Role: RoleMessage, Value: strings.Repeat("m", 500)})
	if text := formatText(sub); !strings.Contains(text, "Message: "+strings.Repeat("m", 150)) || units(text) > telegramLimit {
		t.Errorf("a long form squeezed the message out (%d units):\n%s", units(text), text)
	}

	// An ordinary form is not narrowed: values are shown whole.
	sub = Submission{Site: "example", Topic: "contact", Fields: contact(
		"name", strings.Repeat("n", 160), "email", strings.Repeat("e", 150)+"@x.example", "message", strings.Repeat("m", 900))}
	text := formatText(sub)
	for _, f := range sub.Fields[:2] {
		if !strings.Contains(text, f.Value[:160]) {
			t.Errorf("%s was shortened in a message with room to spare", f.Name)
		}
	}
	if !strings.Contains(text, strings.Repeat("m", 900)) {
		t.Error("the message was shortened in a message with room to spare")
	}
	set(&sub, "message", strings.Repeat("m", 2000))
	if text = formatText(sub); !strings.Contains(text, strings.Repeat("m", 2000)) || units(text) > telegramLimit {
		t.Errorf("a 2000-character message was shortened with room to spare (%d units)", units(text))
	}
}

func TestCheckDescribesForms(t *testing.T) {
	cfg := testConfig(t)
	cfg.Sites["shop"] = "https://shop.example"
	cfg.Routing = loadForms(t, quoteTOML)
	out := cfg.Describe()
	for _, want := range []string{
		"forms\n  every other site (honeypot company_website)\n",
		"    name             text, required, at least 2 characters, at most 160 characters, role name\n",
		"  shop (honeypot fax)\n",
		"    budget           number, at most 1000 characters, min 100, max 50000\n",
		"    interests        text, at most 1000 characters, one of [design, build, support], multiple\n",
		"  team             plan ~ /^team$/ -> inbox (stop)\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("check output lacks %q:\n%s", want, out)
		}
	}
}
