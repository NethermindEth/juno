package felt_test

import (
	"bytes"
	"encoding"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"strings"
	"testing"

	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/utils/cbor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFeltCbor(t *testing.T) {
	val := felt.NewRandom[felt.Felt]()

	encoded, err := cbor.Marshal(val)
	require.NoError(t, err)

	var decoded felt.Felt
	require.NoError(t, cbor.Unmarshal(encoded, &decoded))
	assert.Equal(t, val, &decoded)
}

func TestShortString(t *testing.T) {
	var f felt.Felt

	t.Run("less than 8 digits", func(t *testing.T) {
		_, err := f.SetString("0x1234567")
		require.NoError(t, err)
		assert.Equal(t, "0x1234567", f.ShortString())
	})

	t.Run("8 digits", func(t *testing.T) {
		_, err := f.SetString("0x12345678")
		require.NoError(t, err)
		assert.Equal(t, "0x12345678", f.ShortString())
	})

	t.Run("more than 8 digits", func(t *testing.T) {
		_, err := f.SetString("0x123456789")
		require.NoError(t, err)
		assert.Equal(t, "0x1234...6789", f.ShortString())
	})
}

func TestSetStringRejectsNegative(t *testing.T) {
	for _, value := range []string{"-1", "-0x1", "-123"} {
		t.Run(value, func(t *testing.T) {
			f, err := new(felt.Felt).SetString(value)
			require.Error(t, err, "got %s", f)
		})
	}
}

// TestJSONMarshal_ValueInInterface guards against a bug where felt types serialise
// as [4]uint64 limbs instead of hex strings. This would happen if MarshalText
// used a pointer receiver, which encoding/json cannot call on non-addressable
// values (e.g. struct fields inside a value stored in `any`).
func TestJSONMarshal_ValueInInterface(t *testing.T) {
	f := felt.UnsafeFromString[felt.Felt]("0xdeadbeef")

	// Simulates how jsonrpc server stores handler results:
	//   response.Result = handlerReturnValue (stored as value in `any`)
	type rpcResponse struct {
		Result any `json:"result"`
	}

	tests := []struct {
		name  string
		input any
	}{
		{
			name: "Felt value field in struct value",
			input: struct {
				V felt.Felt `json:"v"`
			}{V: f},
		},
		{
			name: "TransactionHash value field in struct value",
			input: struct {
				V felt.TransactionHash `json:"v"`
			}{V: felt.TransactionHash(f)},
		},
		{
			name: "Hash value field in struct value",
			input: struct {
				V felt.Hash `json:"v"`
			}{V: felt.Hash(f)},
		},
		{
			name: "Address value field in struct value",
			input: struct {
				V felt.Address `json:"v"`
			}{V: felt.Address(f)},
		},
		{
			name: "ClassHash value field in struct value",
			input: struct {
				V felt.ClassHash `json:"v"`
			}{V: felt.ClassHash(f)},
		},
		{
			name: "SierraClassHash value field in struct value",
			input: struct {
				V felt.SierraClassHash `json:"v"`
			}{V: felt.SierraClassHash(f)},
		},
		{
			name: "CasmClassHash value field in struct value",
			input: struct {
				V felt.CasmClassHash `json:"v"`
			}{V: felt.CasmClassHash(f)},
		},
		{
			name: "StateRootHash value field in struct value",
			input: struct {
				V felt.StateRootHash `json:"v"`
			}{V: felt.StateRootHash(f)},
		},
		{
			name: "pointer field works (control)",
			input: struct {
				V *felt.Felt `json:"v"`
			}{V: &f},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := rpcResponse{Result: tt.input}
			b, err := json.Marshal(resp)
			require.NoError(t, err)

			s := string(b)
			t.Logf("JSON output: %s", s)

			// Must contain "0xdeadbeef" as a hex string, not uint64 limbs
			assert.Contains(t, s, "0xdeadbeef",
				"expected hex string, got limbs — pointer-receiver MarshalText"+
					" not called on non-addressable value")
			assert.False(t, strings.Contains(s, "[") && strings.Contains(s, ","),
				"got JSON array (raw [4]uint64 limbs) instead of hex string")
		})
	}
}

func TestFeltMarshalAndUnmarshal(t *testing.T) {
	f := new(felt.Felt).SetBytes([]byte("somebytes"))

	fBytes := f.Marshal()

	f2 := new(felt.Felt)
	f2.Unmarshal(fBytes)

	assert.True(t, f2.Equal(f))
}

func TestMinimalBytes(t *testing.T) {
	var largest felt.Felt
	largest.Sub(new(felt.Zero[felt.Felt]()), new(felt.One[felt.Felt]()))

	for _, tc := range []struct {
		name  string
		value felt.Felt
		want  []byte
	}{
		{"zero is one zero byte", felt.Zero[felt.Felt](), []byte{0}},
		{"one", felt.One[felt.Felt](), []byte{1}},
		{"255", felt.FromUint64[felt.Felt](255), []byte{0xff}},
		{"256", felt.FromUint64[felt.Felt](256), []byte{1, 0}},
		{"largest uint64", felt.FromUint64[felt.Felt](^uint64(0)), bytes.Repeat([]byte{0xff}, 8)},
		{"largest felt", largest, func() []byte { raw := largest.Bytes(); return raw[:] }()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			minimal := tc.value.MinimalBytes()
			require.Equal(t, tc.want, minimal)

			var decoded felt.Felt
			require.NoError(t, decoded.SetMinimalBytes(minimal))
			require.Equal(t, tc.value, decoded)
		})
	}
}

func TestSetMinimalBytes(t *testing.T) {
	t.Run("accepts the legacy 32-byte form", func(t *testing.T) {
		value := felt.FromUint64[felt.Felt](7)
		full := value.Bytes()

		var decoded felt.Felt
		require.NoError(t, decoded.SetMinimalBytes(full[:]))
		require.Equal(t, value, decoded)
	})

	modulus := mustDecodeHex(t, modulusHex)
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"empty", nil},
		{"longer than a felt", make([]byte, felt.Bytes+1)},
		{"modulus", modulus},
	} {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			decoded := felt.FromUint64[felt.Felt](9)
			require.Error(t, decoded.SetMinimalBytes(tc.data))
			require.Equal(t, felt.FromUint64[felt.Felt](9), decoded)
		})
	}
}

func FuzzMinimalBytes(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0, 0, 7})
	f.Add(bytes.Repeat([]byte{0xff}, 32))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 32 {
			data = data[:32]
		}
		var value felt.Felt
		value.SetBytes(data)

		minimal := value.MinimalBytes()
		require.NotEmpty(t, minimal)
		require.True(t, len(minimal) == 1 || minimal[0] != 0, "leading zero in % x", minimal)
		full := value.Bytes()
		require.Equal(t, bytes.TrimLeft(full[:], "\x00"), bytes.TrimLeft(minimal, "\x00"))

		var decoded felt.Felt
		require.NoError(t, decoded.SetMinimalBytes(minimal))
		require.Equal(t, value, decoded)
	})
}

func TestJSONMarshal(t *testing.T) {
	tests := []struct {
		name   string
		hex    string
		expect string
	}{
		{"zero", "0x0", `"0x0"`},
		{"one", "0x1", `"0x1"`},
		{"single digit", "0xf", `"0xf"`},
		{"two digits", "0xff", `"0xff"`},
		{"leading nibble < 0x10", "0xa", `"0xa"`},
		{"leading nibble 0x0a boundary", "0xa0", `"0xa0"`},
		{"small value", "0xdeadbeef", `"0xdeadbeef"`},
		{
			"typical address", "0x49d36570d4e46f48e99674bd3fcc84644ddd6b96f7c741b1562b82f9e004dc7",
			`"0x49d36570d4e46f48e99674bd3fcc84644ddd6b96f7c741b1562b82f9e004dc7"`,
		},
		{
			"max 252-bit value", "0x7ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff",
			`"0x7ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"`,
		},
		{"power of two", "0x100", `"0x100"`},
		{"0x10 boundary", "0x10", `"0x10"`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := felt.UnsafeFromString[felt.Felt](tc.hex)
			got, err := json.Marshal(f)
			require.NoError(t, err)
			assert.Equal(t, tc.expect, string(got))
		})
	}
}

func TestJSONMarshalMatchesString(t *testing.T) {
	for range 1000 {
		f := felt.Random[felt.Felt]()

		jsonBytes, err := json.Marshal(f)
		require.NoError(t, err)

		assert.Equal(t, `"`+f.String()+`"`, string(jsonBytes))
	}
}

func TestJSONUnmarshal(t *testing.T) {
	t.Run("valid values", func(t *testing.T) {
		tests := []struct {
			name  string
			input string
			hex   string
		}{
			{"zero", `"0x0"`, "0x0"},
			{"zero with leading zeros", `"0x0000"`, "0x0"},
			{"one", `"0x1"`, "0x1"},
			{"small", `"0xdeadbeef"`, "0xdeadbeef"},
			{"uppercase X prefix", `"0Xdeadbeef"`, "0xdeadbeef"},
			{"mixed case hex digits", `"0xDeAdBeEf"`, "0xdeadbeef"},
			{
				"64 hex digits with leading zero (padded address)",
				`"0x041d5da3fe4b9a6c0aef883cfec0d45436b51128e1adae80340a941b5f905db6"`,
				"0x41d5da3fe4b9a6c0aef883cfec0d45436b51128e1adae80340a941b5f905db6",
			},
			{
				"max valid felt (P-1)",
				`"0x800000000000011000000000000000000000000000000000000000000000000"`,
				"0x800000000000011000000000000000000000000000000000000000000000000",
			},
			{"odd number of hex digits", `"0xabc"`, "0xabc"},
			{"single digit", `"0x5"`, "0x5"},
			{"leading zero nibble value", `"0x0a"`, "0xa"},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				var f felt.Felt
				err := json.Unmarshal([]byte(tc.input), &f)
				require.NoError(t, err)
				assert.Equal(t, tc.hex, f.String())
			})
		}
	})

	t.Run("invalid values", func(t *testing.T) {
		tests := []struct {
			name    string
			input   string
			wantErr string
		}{
			{"no quotes", `0xdeadbeef`, "invalid character"},
			{"non-string", `5`, "expected a quoted 0x hex string"},
			{"no prefix", `"deadbeef"`, "expected hex string starting with 0x"},
			{"no hex prefix", `"4437ab"`, "expected hex string starting with 0x"},
			{"empty hex", `"0x"`, "expected hex string starting with 0x"},
			{"only quotes", `""`, "expected hex string starting with 0x"},
			{
				"65 hex digits (exceeds 32 bytes)",
				`"0x10000000000000000000000000000000000000000000000000000000000000000"`,
				"value exceeds field size",
			},
			{
				"field modulus P (invalid canonical)",
				`"0x0800000000000011000000000000000000000000000000000000000000000001"`,
				"invalid fp.Element encoding",
			},
			{
				"above modulus with leading zero",
				`"0x0fb01012100000000000000000000000000000000000000000000000000000000"`,
				"value exceeds field size",
			},
			{"invalid hex character", `"0xdeadgbeef"`, "couldn't decode hex value"},
			{"spaces in hex", `"0xdead beef"`, "couldn't decode hex value"},
			{"negative", `"-0x1"`, "expected hex string starting with 0x"},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				var f felt.Felt
				require.ErrorContains(t, json.Unmarshal([]byte(tc.input), &f), tc.wantErr)
			})
		}
	})

	t.Run("null", func(t *testing.T) {
		var f felt.Felt
		require.ErrorContains(t, json.Unmarshal([]byte(`null`), &f), "expected a quoted 0x hex string")
	})
}

func TestJSONUnmarshalV2(t *testing.T) {
	t.Run("hex string", func(t *testing.T) {
		var f felt.Felt
		require.NoError(t, jsonv2.Unmarshal([]byte(`"0xdeadbeef"`), &f))
		assert.Equal(t, "0xdeadbeef", f.String())
	})

	t.Run("null", func(t *testing.T) {
		var f felt.Felt
		require.ErrorContains(t, jsonv2.Unmarshal([]byte(`null`), &f), "expected a quoted 0x hex string")
	})

	t.Run("non-string", func(t *testing.T) {
		var f felt.Felt
		require.ErrorContains(t, jsonv2.Unmarshal([]byte(`5`), &f), "expected a quoted 0x hex string")
	})
}

func TestJSONRoundTrip(t *testing.T) {
	values := []string{
		"0x0",
		"0x1",
		"0xa",
		"0xf",
		"0x10",
		"0xff",
		"0x100",
		"0xdeadbeef",
		"0x49d36570d4e46f48e99674bd3fcc84644ddd6b96f7c741b1562b82f9e004dc7",
		"0x800000000000011000000000000000000000000000000000000000000000000",
	}

	for _, hex := range values {
		t.Run(hex, func(t *testing.T) {
			original := felt.UnsafeFromString[felt.Felt](hex)

			marshalled, err := json.Marshal(&original)
			require.NoError(t, err)

			var decoded felt.Felt
			require.NoError(t, json.Unmarshal(marshalled, &decoded))

			assert.True(t, original.Equal(&decoded),
				"round-trip failed: %s → %s → %s", hex, string(marshalled), decoded.String())
		})
	}
}

func TestJSONRoundTripRandom(t *testing.T) {
	for range 1000 {
		original := felt.NewRandom[felt.Felt]()

		marshalled, err := json.Marshal(&original)
		require.NoError(t, err)

		var decoded felt.Felt
		require.NoError(t, json.Unmarshal(marshalled, &decoded))

		assert.True(t, original.Equal(&decoded),
			"round-trip failed for random felt: marshalled=%s", string(marshalled))
	}
}

func TestFeltsWrappers(t *testing.T) {
	type textCodec interface {
		encoding.TextMarshaler
		encoding.TextAppender
		encoding.TextUnmarshaler
		jsonv2.UnmarshalerFrom
	}

	wrappers := map[string]textCodec{
		"Felt":            new(felt.Felt),
		"Address":         new(felt.Address),
		"Hash":            new(felt.Hash),
		"ClassHash":       new(felt.ClassHash),
		"SierraClassHash": new(felt.SierraClassHash),
		"CasmClassHash":   new(felt.CasmClassHash),
		"TransactionHash": new(felt.TransactionHash),
		"StateRootHash":   new(felt.StateRootHash),
	}

	for name, w := range wrappers {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, json.Unmarshal([]byte(`"0xDEADc0de"`), w))

			got, err := w.MarshalText()
			require.NoError(t, err)
			assert.Equal(t, "0xdeadc0de", string(got))

			appended, err := w.AppendText([]byte("prefix:"))
			require.NoError(t, err)
			assert.Equal(t, "prefix:0xdeadc0de", string(appended))

			require.ErrorContains(t, json.Unmarshal([]byte(`"0xerror"`), w), "couldn't decode hex value")
			require.ErrorContains(t, json.Unmarshal([]byte(`null`), w), "expected a quoted 0x hex string")

			require.NoError(t, w.UnmarshalText([]byte("0xC0DE")))
			got, err = w.MarshalText()
			require.NoError(t, err)
			assert.Equal(t, "0xc0de", string(got))
			require.ErrorContains(t, w.UnmarshalText([]byte("c0de")), "expected hex string starting with 0x")
		})
	}
}

func FuzzFeltMarshal(f *testing.F) {
	f.Add([]byte{0x0})
	f.Add([]byte{0x1})
	f.Add([]byte{0xff})
	f.Add([]byte{0xde, 0xad, 0xbe, 0xef})

	f.Fuzz(func(t *testing.T, b []byte) {
		original := new(felt.Felt).SetBytes(b)

		text, err := original.MarshalText()
		require.NoError(t, err)
		assert.Equal(t, original.String(), string(text))

		marshalled, err := json.Marshal(original)
		require.NoError(t, err)
		assert.Equal(t, `"`+string(text)+`"`, string(marshalled))

		var decoded felt.Felt
		require.NoError(t, json.Unmarshal(marshalled, &decoded))
		assert.True(t, original.Equal(&decoded),
			"round-trip failed: marshalled=%s", string(marshalled))
	})
}

func FuzzFeltUnmarshal(f *testing.F) {
	f.Add([]byte(`"0x0"`))
	f.Add([]byte(`"0xdeadbeef"`))
	f.Add([]byte(`"0Xabc"`))
	f.Add([]byte(`"0x800000000000011000000000000000000000000000000000000000000000000"`))
	f.Add([]byte(`"0x1` + strings.Repeat("0", 64) + `"`)) // 65 digits, over the limit
	f.Add([]byte(`"0x"`))
	f.Add([]byte(`""`))
	f.Add([]byte(`"`))
	f.Add([]byte(`5`))
	f.Add([]byte(`null`))
	f.Add([]byte(``))

	f.Fuzz(func(t *testing.T, data []byte) {
		var decoded felt.Felt
		if err := json.Unmarshal(data, &decoded); err != nil {
			return // rejecting is fine
		}

		// Only a quoted string can be accepted; the decoder tolerates surrounding whitespace.
		quoted := strings.TrimSpace(string(data))
		reference, err := new(felt.Felt).SetString(quoted[1 : len(quoted)-1])
		require.NoError(t, err, "accepted %q that SetString rejects", data)
		assert.True(t, decoded.Equal(reference), "input %q: got %s want %s",
			data, decoded.String(), reference.String(),
		)

		marshalled, err := json.Marshal(decoded)
		require.NoError(t, err)

		var roundTrip felt.Felt
		require.NoError(t, json.Unmarshal(marshalled, &roundTrip))
		assert.True(t, decoded.Equal(&roundTrip))
	})
}

func TestJSONMapKey(t *testing.T) {
	one := felt.FromUint64[felt.Felt](1)
	big := felt.NewUnsafeFromString[felt.Felt](
		"0x7cdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789",
	)

	t.Run("v1 round trip", func(t *testing.T) {
		in := map[felt.Felt]int{one: 1, *big: 2}
		data, err := json.Marshal(in)
		require.NoError(t, err)
		assert.JSONEq(t,
			`{"0x1":1,"0x7cdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789":2}`,
			string(data),
		)

		var out map[felt.Felt]int
		require.NoError(t, json.Unmarshal(data, &out))
		assert.Equal(t, in, out)
	})

	t.Run("v2 round trip", func(t *testing.T) {
		in := map[felt.Address]string{felt.Address(one): "a"}
		data, err := jsonv2.Marshal(in)
		require.NoError(t, err)

		var out map[felt.Address]string
		require.NoError(t, jsonv2.Unmarshal(data, &out))
		assert.Equal(t, in, out)
	})

	t.Run("invalid key", func(t *testing.T) {
		var out map[felt.Felt]int
		err := json.Unmarshal([]byte(`{"abc":1}`), &out)
		require.ErrorContains(t, err, "expected hex string starting with 0x")
	})
}

func TestFromMinimalBytes(t *testing.T) {
	value := felt.FromUint64[felt.Felt](1 << 40)
	full := value.Bytes()
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"minimal form", value.MinimalBytes()},
		{"32-byte form", full[:]},
	} {
		t.Run("accepts the "+tc.name, func(t *testing.T) {
			decoded, err := felt.FromMinimalBytes[felt.Felt](tc.data)
			require.NoError(t, err)
			require.Equal(t, value, decoded)
		})
	}

	t.Run("rejects empty input with a zero result", func(t *testing.T) {
		decoded, err := felt.FromMinimalBytes[felt.Felt](nil)
		require.Error(t, err)
		require.Equal(t, felt.Zero[felt.Felt](), decoded)
	})
}
