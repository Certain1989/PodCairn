package podcairn

import (
	"fmt"
	"math"
	"strconv"
	"time"
)

// localPreferences is the nonsecret, restart-applied portion of deployment
// configuration. Archive-scoped policies and bootstrap credentials are not
// preferences. A preference is absent until explicitly saved or overridden.
type localPreferences struct {
	poll, verify, verifyDuration time.Duration
	verifyBytes                  int64
	verifyObjects                int
	logFormat                    string
	verifyRSSHints               bool
	directoryApple               bool
	reserve                      diskReservePolicy
	budgets                      resourceBudgets
}

// Scheduled verification is on by default. A daily pass of this size rereads
// roughly 56 GiB a week; new files are verified separately after they arrive.
const (
	defaultVerifyInterval       = 24 * time.Hour
	defaultVerifyBytes    int64 = 8 << 30
	defaultVerifyObjects        = 512
)

func defaultLocalPreferences() localPreferences {
	return localPreferences{poll: time.Hour, verify: defaultVerifyInterval, verifyBytes: defaultVerifyBytes, verifyObjects: defaultVerifyObjects, verifyDuration: verificationPassDuration, logFormat: "text", reserve: defaultDiskReserve(), budgets: defaultResourceBudgets()}
}

// Only the bounded set of known names may occur in this transient input or
// display representation. The persistent record uses individual typed columns.
type preferenceValues map[string]string

type preferenceField struct {
	name             string
	minimum, maximum int64
	budget           *int
	wide             *int64
	duration         *time.Duration
	allowOff         bool
	text             *string
	boolean          *bool
}

func (p *localPreferences) fields() []preferenceField {
	fields := []preferenceField{
		{name: "POLL_INTERVAL", duration: &p.poll, minimum: int64(time.Minute), maximum: math.MaxInt64},
		{name: "VERIFY_INTERVAL", duration: &p.verify, minimum: int64(time.Hour), maximum: int64(365 * 24 * time.Hour), allowOff: true},
		{name: "VERIFY_BYTES", wide: &p.verifyBytes, minimum: 64 << 20, maximum: 64 << 30},
		{name: "VERIFY_OBJECTS", budget: &p.verifyObjects, minimum: 1, maximum: 4096},
		{name: "VERIFY_DURATION", duration: &p.verifyDuration, minimum: int64(time.Minute), maximum: int64(30 * time.Minute)},
		{name: "VERIFY_RSS_HINTS", boolean: &p.verifyRSSHints},
		{name: "LOG_FORMAT", text: &p.logFormat},
		{name: "DIRECTORY_APPLE", boolean: &p.directoryApple},
		{name: "DISK_RESERVE_BYTES", wide: &p.reserve.absolute, minimum: defaultEpisodeBytes, maximum: math.MaxInt64},
		{name: "DISK_RESERVE_PERCENT", wide: &p.reserve.percent, maximum: 99},
	}
	for _, f := range p.budgets.fields() {
		fields = append(fields, preferenceField{name: f.name, budget: f.value, minimum: int64(f.min), maximum: int64(f.max)})
	}
	return fields
}

func (f preferenceField) set(raw string) error {
	switch {
	case f.duration != nil:
		if f.allowOff && raw == "off" {
			*f.duration = 0
			return nil
		}
		d, err := time.ParseDuration(raw)
		if err != nil {
			return f.outOfRange("")
		}
		if int64(d) < f.minimum || int64(d) > f.maximum {
			return f.outOfRange(d.String())
		}
		*f.duration = d
	case f.text != nil:
		if raw != "text" && raw != "json" {
			return fmt.Errorf("%s must be text or json", settingTitle(f.name))
		}
		*f.text = raw
	case f.boolean != nil:
		if raw != "true" && raw != "false" {
			return fmt.Errorf("%s must be true or false", settingTitle(f.name))
		}
		*f.boolean = raw == "true"
	default:
		n, err := strconv.ParseUint(raw, 10, 63)
		if err != nil {
			return f.outOfRange("")
		}
		if n < uint64(f.minimum) || n > uint64(f.maximum) {
			return f.outOfRange(strconv.FormatUint(n, 10))
		}
		if f.budget != nil {
			*f.budget = int(n)
		} else {
			*f.wide = int64(n)
		}
	}
	return nil
}

func (f preferenceField) value() string {
	switch {
	case f.duration != nil:
		if f.allowOff && *f.duration == 0 {
			return "off"
		}
		return f.duration.String()
	case f.text != nil:
		return *f.text
	case f.boolean != nil:
		return strconv.FormatBool(*f.boolean)
	case f.budget != nil:
		return strconv.Itoa(*f.budget)
	default:
		return strconv.FormatInt(*f.wide, 10)
	}
}

func (p localPreferences) values() preferenceValues {
	out := make(preferenceValues, 28)
	for _, f := range p.fields() {
		out[f.name] = f.value()
	}
	return out
}

// Parse supplied fields against the same vocabulary and ranges regardless of
// source. Whole-vector validation occurs only after all edits have been applied.
func (p *localPreferences) apply(values preferenceValues) error {
	matched := 0
	for _, f := range p.fields() {
		if raw, ok := values[f.name]; ok {
			if err := f.set(raw); err != nil {
				return err
			}
			matched++
		}
	}
	if matched != len(values) {
		return fmt.Errorf("unknown preference field")
	}
	return nil
}

// Validate the saved fallback independently, even when an environment override
// would hide its invalidity. Never save the effective override vector.
func resolveLocalPreferences(saved, overrides preferenceValues) (fallback, effective localPreferences, err error) {
	fallback = defaultLocalPreferences()
	if err = fallback.apply(saved); err != nil {
		return
	}
	if _, err = fallback.budgets.checked(); err != nil {
		return
	}
	effective = fallback
	if err = effective.apply(overrides); err != nil {
		return
	}
	if _, err = effective.budgets.checked(); err != nil {
		err = fmt.Errorf("together with the values set by environment variables: %w", err)
	}
	return
}

func localPreferenceOverrides(lookup func(string) (string, bool)) preferenceValues {
	p := defaultLocalPreferences()
	out := make(preferenceValues)
	for _, f := range p.fields() {
		if value, present := lookup(f.name); present {
			out[f.name] = value
		}
	}
	return out
}
