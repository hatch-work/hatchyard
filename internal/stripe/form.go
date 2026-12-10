package stripe

import (
	"fmt"
	"net/url"
	"strconv"
)

// encodeForm writes params the way Stripe reads them: nested maps as
// a[b][c], lists of objects as a[0][b], and lists of plain values as a[]
// (expand[], lookup_keys[]). Keys come out sorted, so the output is stable.
// A nil value is left out.
func encodeForm(params map[string]any) string {
	v := url.Values{}
	for k, val := range params {
		addForm(v, k, val)
	}
	return v.Encode()
}

func addForm(v url.Values, key string, val any) {
	switch x := val.(type) {
	case nil:
	case string:
		v.Add(key, x)
	case bool:
		v.Add(key, strconv.FormatBool(x))
	case int:
		v.Add(key, strconv.Itoa(x))
	case int64:
		v.Add(key, strconv.FormatInt(x, 10))
	case map[string]string:
		for k, s := range x {
			v.Add(key+"["+k+"]", s)
		}
	case map[string]any:
		for k, s := range x {
			addForm(v, key+"["+k+"]", s)
		}
	case []string:
		for _, s := range x {
			v.Add(key+"[]", s)
		}
	case []map[string]any:
		for i, m := range x {
			addForm(v, key+"["+strconv.Itoa(i)+"]", m)
		}
	default:
		// Only this package builds params, so this is a programming error.
		panic(fmt.Sprintf("stripe: cannot form-encode %T", val))
	}
}
