package array

import "testing"

func n(i int) *int { return &i }

// The results are PostgreSQL's (array_set_element, array_set_slice, array_get_slice).
func TestValueAssignment(t *testing.T) {
	five := Elem{Text: "5"}
	for _, tc := range []struct {
		in, want string
		do       func(Value) (Value, *InputError)
	}{
		{"{}", "{5}", func(v Value) (Value, *InputError) { return v.SetElement([]int{1}, five) }},
		{"{}", "[3:3]={5}", func(v Value) (Value, *InputError) { return v.SetElement([]int{3}, five) }},
		{"{1,2}", "{1,2,NULL,5}", func(v Value) (Value, *InputError) { return v.SetElement([]int{4}, five) }},
		{"{1,2}", "[-1:2]={5,NULL,1,2}", func(v Value) (Value, *InputError) { return v.SetElement([]int{-1}, five) }},
		{"{{1,2},{3,4}}", "{{1,2},{5,4}}", func(v Value) (Value, *InputError) { return v.SetElement([]int{2, 1}, five) }},
		{"{1,2,3}", "{1,8,9}", func(v Value) (Value, *InputError) {
			return v.SetSlice([]*int{n(2)}, []*int{nil}, Value{Dims: []int{2}, Lower: []int{1}, Elems: []Elem{{Text: "8"}, {Text: "9"}}})
		}},
		{"{{1,2},{3,4}}", "{{2},{4}}", func(v Value) (Value, *InputError) {
			return v.Slice([]*int{nil, n(2)}, []*int{nil, n(2)}), nil
		}},
	} {
		v, err := Parse(tc.in, ',')
		if err != nil {
			t.Fatal(err)
		}
		got, err := tc.do(v)
		if err != nil {
			t.Errorf("%s: %v, want %s", tc.in, err, tc.want)
		} else if got.Text(',') != tc.want {
			t.Errorf("%s became %s, want %s", tc.in, got.Text(','), tc.want)
		}
		if v.Text(',') != tc.in {
			t.Errorf("the source %s changed to %s", tc.in, v.Text(','))
		}
	}
	v, _ := Parse("{{1,2}}", ',')
	if _, err := v.SetElement([]int{3, 1}, five); err == nil || err.Message != "array subscript out of range" {
		t.Errorf("no error for a subscript out of range: %v", err)
	}
}
