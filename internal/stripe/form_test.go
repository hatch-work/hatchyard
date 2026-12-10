package stripe

import (
	"net/url"
	"testing"
)

func TestEncodeForm(t *testing.T) {
	cases := []struct {
		name   string
		params map[string]any
		want   string
	}{
		{"empty", map[string]any{}, ""},
		{"nil is left out", map[string]any{"a": nil, "b": "x"}, "b=x"},
		{"plain values", map[string]any{"mode": "subscription", "confirm": true, "amount": int64(1499), "n": 2},
			"amount=1499&confirm=true&mode=subscription&n=2"},
		{"metadata", map[string]any{"metadata": map[string]string{"team": "t_1", "plan": "basic"}},
			"metadata%5Bplan%5D=basic&metadata%5Bteam%5D=t_1"},
		{"line items", map[string]any{"line_items": []map[string]any{
			{"price": "price_test1", "quantity": int64(1)},
			{"price": "price_test2", "quantity": int64(3)},
		}}, "line_items%5B0%5D%5Bprice%5D=price_test1&line_items%5B0%5D%5Bquantity%5D=1&line_items%5B1%5D%5Bprice%5D=price_test2&line_items%5B1%5D%5Bquantity%5D=3"},
		{"deep nesting", map[string]any{"line_items": []map[string]any{{
			"price_data": map[string]any{"currency": "usd", "unit_amount": int64(1499), "product_data": map[string]any{"name": "example.com"}},
		}}}, "line_items%5B0%5D%5Bprice_data%5D%5Bcurrency%5D=usd&line_items%5B0%5D%5Bprice_data%5D%5Bproduct_data%5D%5Bname%5D=example.com&line_items%5B0%5D%5Bprice_data%5D%5Bunit_amount%5D=1499"},
		{"expand[] keeps order", map[string]any{"expand": []string{"subscription", "customer"}},
			"expand%5B%5D=subscription&expand%5B%5D=customer"},
		{"lookup_keys[]", map[string]any{"lookup_keys": []string{"hatchyard_basic_month"}},
			"lookup_keys%5B%5D=hatchyard_basic_month"},
		{"escaping", map[string]any{"success_url": "https://console.example.com/billing/return?s={CHECKOUT_SESSION_ID}&x=a b"},
			"success_url=https%3A%2F%2Fconsole.example.com%2Fbilling%2Freturn%3Fs%3D%7BCHECKOUT_SESSION_ID%7D%26x%3Da+b"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := encodeForm(c.params)
			if got != c.want {
				t.Fatalf("got  %s\nwant %s", got, c.want)
			}
			// It must also read back as the keys Stripe expects.
			if _, err := url.ParseQuery(got); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestEncodeFormStable(t *testing.T) {
	p := map[string]any{"metadata": map[string]string{"c": "3", "a": "1", "b": "2"}, "z": "1", "a": "2"}
	first := encodeForm(p)
	for range 50 {
		if got := encodeForm(p); got != first {
			t.Fatalf("output changed between runs: %s vs %s", got, first)
		}
	}
}

func TestEncodeFormUnknownTypePanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("expected a panic for an unsupported type")
		}
	}()
	encodeForm(map[string]any{"x": 1.5})
}
