package forms

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// A form is the set of fields a site's endpoint accepts and the rules each
// value must meet. Forms are declared in the routing file; a site without one
// of its own uses the default form, and a deployment that declares none uses
// defaultForm.

// Field types.
const (
	TypeText   = "text"
	TypeEmail  = "email"
	TypeURL    = "url"
	TypeNumber = "number"
)

// Field roles. A role tells the relay what a field means where its meaning
// matters: spam scoring, and how a chat message is laid out. At most one field
// of a form holds each role.
const (
	RoleName    = "name"    // the sender's name: a URL here is a spam signal
	RoleEmail   = "email"   // the sender's address: named in a burst digest
	RoleMessage = "message" // the free text: scored for links, shown last
)

// Limits on what a form may declare. They bound the size of a stored row and
// of a chat message, whatever the routing file says.
const (
	maxFormFields    = 40
	maxFieldLength   = 10000
	defaultMaxLength = 1000
	maxTopicLength   = 80
	// maxBodyBytes caps a request. A form at every limit above fits with room
	// to spare; nothing larger is a contact form.
	maxBodyBytes = 1 << 20
)

// Control fields are read by the relay itself and cannot be declared in a
// form: the site the submission is for, the topic routes select on, and where
// a browser without JavaScript is sent back to.
var controlFields = []string{"site", "topic", "returnTo"}

const defaultHoneypot = "company_website"

var fieldNamePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,39}$`)

// FieldConfig declares one field of a form.
type FieldConfig struct {
	Name  string `toml:"name"`  // the form field's name
	Label string `toml:"label"` // shown in chats; defaults to the name, capitalised
	Type  string `toml:"type"`  // text (default) | email | url | number
	Role  string `toml:"role"`  // name | email | message

	Required  bool     `toml:"required"`
	MinLength int      `toml:"min_length"` // in characters, for a value that is present
	MaxLength int      `toml:"max_length"` // longer values are shortened to this
	Pattern   string   `toml:"pattern"`    // RE2 expression the whole value must match
	OneOf     []string `toml:"one_of"`     // the only values accepted
	Multiple  bool     `toml:"multiple"`   // accept the field more than once, as checkboxes send it
	Min       *float64 `toml:"min"`        // number: lowest value accepted
	Max       *float64 `toml:"max"`        // number: highest value accepted

	pattern *regexp.Regexp
}

// FormConfig declares the fields of one or more sites' forms.
type FormConfig struct {
	// Sites this form applies to. The form that names none is the default,
	// used by every site without a form of its own.
	Sites []string `toml:"sites"`
	// Honeypot is a field people never see and bots fill in. A submission
	// carrying it is stored as spam and answered as if it had been accepted.
	Honeypot string        `toml:"honeypot"`
	Fields   []FieldConfig `toml:"fields"`
}

// defaultForm is the form of a deployment that declares none: a contact form
// with a name, an address and a message.
func defaultForm() FormConfig {
	f := FormConfig{
		Honeypot: defaultHoneypot,
		Fields: []FieldConfig{
			{Name: "name", Role: RoleName, Required: true, MinLength: 2, MaxLength: 160},
			{Name: "email", Type: TypeEmail, Role: RoleEmail, Required: true, MaxLength: 320},
			{Name: "phone", MaxLength: 30},
			{Name: "company", MaxLength: 200},
			{Name: "message", Role: RoleMessage, MaxLength: 2000},
		},
	}
	if err := f.validate("default form"); err != nil {
		panic(err) // the built-in form is checked by the tests
	}
	return f
}

// validate fills in defaults and rejects a form that could not work.
func (f *FormConfig) validate(where string) error {
	var errs []string
	fail := func(format string, args ...any) { errs = append(errs, fmt.Sprintf(format, args...)) }

	if f.Honeypot == "" {
		f.Honeypot = defaultHoneypot
	}
	if !fieldNamePattern.MatchString(f.Honeypot) || slices.Contains(controlFields, f.Honeypot) {
		fail("honeypot %q is not a usable field name", f.Honeypot)
	}
	if len(f.Fields) == 0 {
		fail("declares no fields")
	}
	if len(f.Fields) > maxFormFields {
		fail("declares %d fields; the limit is %d", len(f.Fields), maxFormFields)
	}

	names, roles := map[string]bool{}, map[string]bool{}
	for i := range f.Fields {
		c := &f.Fields[i]
		bad := func(format string, args ...any) {
			fail("field %q: %s", c.Name, fmt.Sprintf(format, args...))
		}
		switch {
		case !fieldNamePattern.MatchString(c.Name):
			bad("name must match %s", fieldNamePattern)
		case slices.Contains(controlFields, c.Name):
			bad("is read by the relay itself and cannot be declared (%s)", strings.Join(controlFields, ", "))
		case c.Name == f.Honeypot:
			bad("is the honeypot")
		case names[c.Name]:
			bad("declared twice")
		}
		names[c.Name] = true

		if c.Label == "" {
			c.Label = labelOf(c.Name)
		}
		if c.Type == "" {
			c.Type = TypeText
		}
		if !slices.Contains([]string{TypeText, TypeEmail, TypeURL, TypeNumber}, c.Type) {
			bad("unknown type %q (text, email, url, number)", c.Type)
		}
		if c.Role != "" {
			if !slices.Contains([]string{RoleName, RoleEmail, RoleMessage}, c.Role) {
				bad("unknown role %q (name, email, message)", c.Role)
			}
			if roles[c.Role] {
				bad("role %q is already held by another field", c.Role)
			}
			roles[c.Role] = true
		}

		if c.MaxLength == 0 {
			c.MaxLength = defaultMaxLength
		}
		if c.MaxLength < 1 || c.MaxLength > maxFieldLength {
			bad("max_length must be between 1 and %d", maxFieldLength)
		}
		if c.MinLength < 0 || c.MinLength > c.MaxLength {
			bad("min_length must be between 0 and max_length")
		}
		if (c.Min != nil || c.Max != nil) && c.Type != TypeNumber {
			bad("min and max apply to type number")
		}
		if c.Min != nil && c.Max != nil && *c.Min > *c.Max {
			bad("min is above max")
		}
		if c.Pattern != "" {
			// Compiled on its own first: an expression that only compiles
			// once wrapped, such as `a)|(b`, would escape the anchors.
			if _, err := regexp.Compile(c.Pattern); err != nil {
				bad("pattern: %v", err)
			} else {
				c.pattern = regexp.MustCompile(`^(?:` + c.Pattern + `)$`)
			}
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s: %s", where, strings.Join(errs, "; "))
	}
	return nil
}

// labelOf names a field for people: "company_size" reads "Company size".
func labelOf(name string) string {
	words := strings.FieldsFunc(name, func(r rune) bool { return r == '-' || r == '_' })
	label := []rune(strings.Join(words, " "))
	if len(label) == 0 {
		return name
	}
	label[0] = unicode.ToUpper(label[0])
	return string(label)
}

// Reasons a value is refused. They are returned to a JSON client by field
// name, so a form can show the problem next to the input.
const (
	ErrRequired   = "required"
	ErrTooShort   = "too_short"
	ErrInvalid    = "invalid"
	ErrNotAllowed = "not_allowed"
	ErrOutOfRange = "out_of_range"
)

// read takes the form's fields out of a request's values. Every declared
// field is returned, in order, whether or not it was sent, so a submission
// always has the shape of its form. problems maps each field that broke a
// rule to the reason; it is empty for a valid submission.
func (f *FormConfig) read(values url.Values) (fields []Field, problems map[string]string) {
	problems = map[string]string{}
	fields = make([]Field, len(f.Fields))
	for i := range f.Fields {
		c := &f.Fields[i]
		parts := c.values(values[c.Name])
		fields[i] = Field{Name: c.Name, Label: c.Label, Role: c.Role, Value: strings.Join(parts, valueSeparator)}
		if reason := c.check(parts); reason != "" {
			problems[c.Name] = reason
		}
	}
	return fields, problems
}

// valueSeparator joins the values of a field sent more than once.
const valueSeparator = ", "

// values returns what is kept of the field as it was sent: each value trimmed
// and shortened to max_length, blanks dropped. A field that is not multiple
// keeps its first value alone, as a browser sends one. A multiple field keeps
// whole values for as long as they fit in max_length together.
//
// The rules are checked against exactly these values, so what is stored is
// always what was validated.
func (c *FieldConfig) values(raw []string) []string {
	if !c.Multiple && len(raw) > 1 {
		raw = raw[:1]
	}
	var out []string
	length := 0
	for _, v := range raw {
		v = normalizeText(v, c.MaxLength)
		if v == "" {
			continue
		}
		if c.Type == TypeEmail {
			v = strings.ToLower(v)
		}
		length += len([]rune(v))
		if len(out) > 0 {
			length += len(valueSeparator)
		}
		if length > c.MaxLength {
			break
		}
		out = append(out, v)
	}
	return out
}

// decimal is a number as a person writes one. ParseFloat alone would also
// take NaN, Inf and hexadecimal.
var decimal = regexp.MustCompile(`^[+-]?[0-9]+(\.[0-9]+)?$`)

// check returns why the field's values break its rules, or "".
func (c *FieldConfig) check(parts []string) string {
	if len(parts) == 0 {
		if c.Required {
			return ErrRequired
		}
		return ""
	}
	for _, part := range parts {
		if len([]rune(part)) < c.MinLength {
			return ErrTooShort
		}
		switch c.Type {
		case TypeEmail:
			if !isValidEmail(part) {
				return ErrInvalid
			}
		case TypeURL:
			u, err := url.Parse(part)
			if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
				return ErrInvalid
			}
		case TypeNumber:
			n, err := strconv.ParseFloat(part, 64)
			if err != nil || !decimal.MatchString(part) {
				return ErrInvalid
			}
			if (c.Min != nil && n < *c.Min) || (c.Max != nil && n > *c.Max) {
				return ErrOutOfRange
			}
		}
		if c.pattern != nil && !c.pattern.MatchString(part) {
			return ErrInvalid
		}
		if len(c.OneOf) > 0 && !slices.Contains(c.OneOf, part) {
			return ErrNotAllowed
		}
	}
	return ""
}

// Field is one value of a submission, with what is needed to show it: a
// stored submission is rendered the same way after the form that took it has
// changed.
type Field struct {
	Name  string `json:"name"`
	Label string `json:"label"`
	Role  string `json:"role,omitempty"`
	Value string `json:"value"`
}

// Value returns the submission's value for the field called name, or "".
func (s Submission) Value(name string) string {
	for _, f := range s.Fields {
		if f.Name == name {
			return f.Value
		}
	}
	return ""
}

// role returns the value of the field holding role, or "".
func (s Submission) role(role string) string {
	for _, f := range s.Fields {
		if f.Role == role {
			return f.Value
		}
	}
	return ""
}

// describe summarises a field's rules for the check command.
func (c *FieldConfig) describe() string {
	parts := []string{c.Type}
	add := func(ok bool, format string, args ...any) {
		if ok {
			parts = append(parts, fmt.Sprintf(format, args...))
		}
	}
	add(c.Required, "required")
	add(c.MinLength > 0, "at least %d characters", c.MinLength)
	add(true, "at most %d characters", c.MaxLength)
	add(c.Min != nil, "min %v", deref(c.Min))
	add(c.Max != nil, "max %v", deref(c.Max))
	add(c.Pattern != "", "matches /%s/", c.Pattern)
	add(len(c.OneOf) > 0, "one of [%s]", strings.Join(c.OneOf, ", "))
	add(c.Multiple, "multiple")
	add(c.Role != "", "role %s", c.Role)
	return strings.Join(parts, ", ")
}

func deref(v *float64) float64 {
	if v == nil {
		return 0
	}
	return *v
}
