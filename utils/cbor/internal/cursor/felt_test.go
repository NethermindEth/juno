// These tests pin the felt readers to Juno's felt form, as rfc8949_test.go pins the primitives to
// the RFC. A felt is the only type the Cursor reads that the RFC does not define.

package cursor_test

import (
	"slices"
	"testing"

	"github.com/NethermindEth/juno/utils/cbor/internal/cursor"
	"github.com/stretchr/testify/require"
)

// A felt is an array of four unsigned integers, the limbs of its Montgomery form, each written as
// short as its value allows. Juno writes every limb on eight bytes.
func TestLimbs(t *testing.T) {
	tests := []struct {
		name string
		data []byte
		want [cursor.Limbs]uint64
	}{
		{"one byte limbs", []byte{0x84, 0x01, 0x02, 0x03, 0x04}, [4]uint64{1, 2, 3, 4}},
		{
			"limbs of every width",
			[]byte{
				0x84, 0x17, 0x18, 0x18, 0x19, 0x01, 0x00, 0x1a, 0x00, 0x01, 0x00, 0x00,
			},
			[4]uint64{23, 24, 256, 65536},
		},
		{
			"eight byte limbs",
			[]byte{
				0x84,
				0x1b, 0, 0, 0, 0, 0, 0, 0, 1,
				0x1b, 0, 0, 0, 0, 0, 0, 1, 0,
				0x1b, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08,
				0x1b, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
			},
			[4]uint64{1, 256, 0x0102030405060708, 0xffffffffffffffff},
		},
		{"a shorter array leaves the rest zero", []byte{0x82, 0x05, 0x06}, [4]uint64{5, 6, 0, 0}},
		{"a longer array is cut off", []byte{0x85, 0x01, 0x02, 0x03, 0x04, 0x05}, [4]uint64{1, 2, 3, 4}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := cursor.NewCursor(slices.Concat(tt.data, []byte{0xf6})) // null, to see where the felt ends
			var got [cursor.Limbs]uint64
			require.NoError(t, c.Limbs(&got))
			require.Equal(t, tt.want, got)
			require.Equal(t, []byte{0xf6}, c.Remaining())
		})
	}
}

func TestLimbsRejects(t *testing.T) {
	tests := []struct {
		name string
		data []byte
		err  error
	}{
		{"not a felt", []byte{0x61, 'a'}, cursor.ErrType},
		{"a negative word", []byte{0x84, 0x01, 0x20, 0x03, 0x04}, cursor.ErrType},
		{"a word of another type", []byte{0x84, 0x01, 0x61, 'a', 0x03, 0x04}, cursor.ErrType},
		{"a tag around a word", []byte{0x84, 0x01, 0xc4, 0x02, 0x03, 0x04}, cursor.ErrUnsupported},
		{"too few words", []byte{0x84, 0x01, 0x02}, cursor.ErrTruncated},
		{"an indefinite-length array", []byte{0x9f, 0x01, 0x02, 0x03, 0x04, 0xff}, cursor.ErrUnsupported},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := cursor.NewCursor(tt.data)
			got := [cursor.Limbs]uint64{9, 9, 9, 9}
			require.ErrorIs(t, c.Limbs(&got), tt.err)
			require.Equal(t, [cursor.Limbs]uint64{9, 9, 9, 9}, got, "dst is written only on success")
			require.Zero(t, c.Pos(), "nothing is consumed on error")
		})
	}
}

func TestLimbSlice(t *testing.T) {
	type felt [cursor.Limbs]uint64

	t.Run("reads an array of felts", func(t *testing.T) {
		c := cursor.NewCursor([]byte{
			0x82,                         // array of 2
			0x84, 0x01, 0x02, 0x03, 0x04, // [1, 2, 3, 4]
			0x84, 0x05, 0x06, 0x07, 0x08, // [5, 6, 7, 8]
		})

		felts, err := cursor.LimbSlice[felt](&c)
		require.NoError(t, err)
		require.Equal(t, []felt{{1, 2, 3, 4}, {5, 6, 7, 8}}, felts)
	})

	t.Run("null is a nil slice", func(t *testing.T) {
		c := cursor.NewCursor([]byte{0xf6}) // null

		felts, err := cursor.LimbSlice[felt](&c)
		require.NoError(t, err)
		require.Nil(t, felts)
	})

	t.Run("an empty array is an empty slice that is not nil", func(t *testing.T) {
		c := cursor.NewCursor([]byte{0x80}) // an empty array

		felts, err := cursor.LimbSlice[felt](&c)
		require.NoError(t, err)
		require.NotNil(t, felts)
		require.Empty(t, felts)
	})

	t.Run("a count the input cannot hold is refused before anything is allocated", func(t *testing.T) {
		c := cursor.NewCursor([]byte{
			0x9a, 0xff, 0xff, 0xff, 0xff, // array of 2^32-1, the count in four bytes
			0x84, 0x01, 0x02, 0x03, 0x04, // a single felt
		})

		_, err := cursor.LimbSlice[felt](&c)
		require.ErrorIs(t, err, cursor.ErrUnsupported)
		require.Zero(t, c.Pos())
	})
}

func TestLimbSliceRejectsAnElementThatIsNotAFelt(t *testing.T) {
	type felt [cursor.Limbs]uint64
	c := cursor.NewCursor([]byte{
		0x82,                         // array of 2
		0x84, 0x01, 0x02, 0x03, 0x04, // [1, 2, 3, 4]
		0x01,                   // the integer 1, not a felt
		0xf6, 0xf6, 0xf6, 0xf6, // nulls, so that the count is believed
	})

	_, err := cursor.LimbSlice[felt](&c)
	require.ErrorIs(t, err, cursor.ErrType)
	require.Zero(t, c.Pos(), "nothing is consumed on error")
}

func TestFelt(t *testing.T) {
	type felt [cursor.Limbs]uint64

	t.Run("reads into a type with a felt's layout", func(t *testing.T) {
		c := cursor.NewCursor([]byte{0x84, 0x01, 0x02, 0x03, 0x04, 0xf6})
		var got felt

		require.NoError(t, cursor.Felt(&c, &got))
		require.Equal(t, felt{1, 2, 3, 4}, got)
		require.Equal(t, []byte{0xf6}, c.Remaining())
	})
}

// A felt is an array, so reading one takes a nesting level, as does the slice around a slice of
// them. The levels are free again when the read is over.
func TestFeltNesting(t *testing.T) {
	type felt [cursor.Limbs]uint64
	limit := nestingLimit(t)
	data := func(open int, item ...byte) []byte {
		return append(nested(open), item...)
	}
	// A felt in each form the reader has a path for.
	forms := map[string][]byte{
		"short limbs": {0x84, 0x01, 0x02, 0x03, 0x04},
		"wide limbs": {
			0x84,
			0x1b, 0, 0, 0, 0, 0, 0, 0, 1,
			0x1b, 0, 0, 0, 0, 0, 0, 0, 2,
			0x1b, 0, 0, 0, 0, 0, 0, 0, 3,
			0x1b, 0, 0, 0, 0, 0, 0, 0, 4,
		},
		"a longer array": {0x85, 0x01, 0x02, 0x03, 0x04, 0x05},
	}

	for name, item := range forms {
		t.Run("a felt, "+name, func(t *testing.T) {
			c := cursor.NewCursor(data(limit-1, item...))
			openLevels(t, &c, limit-1)
			var got felt
			require.NoError(t, cursor.Felt(&c, &got), "one level is left")
			require.Zero(t, c.Len())

			c = cursor.NewCursor(data(limit, item...))
			openLevels(t, &c, limit)
			pos := c.Pos()
			got = felt{9, 9, 9, 9}
			require.ErrorIs(t, cursor.Felt(&c, &got), cursor.ErrDepth, "no level is left")
			require.Equal(t, pos, c.Pos())
			require.Equal(t, felt{9, 9, 9, 9}, got)
		})
	}

	slice := func(felts ...[]byte) []byte {
		out := []byte{0x80 | byte(len(felts))}
		for _, felt := range felts {
			out = append(out, felt...)
		}
		return out
	}

	for name, item := range forms {
		t.Run("a slice of felts, "+name, func(t *testing.T) {
			one := slice(item)

			c := cursor.NewCursor(data(limit-2, one...))
			openLevels(t, &c, limit-2)
			got, err := cursor.LimbSlice[felt](&c)
			require.NoError(t, err, "a level for the slice and one for its felts are left")
			require.Len(t, got, 1)
			require.Zero(t, c.Len())

			c = cursor.NewCursor(data(limit-1, one...))
			openLevels(t, &c, limit-1)
			pos := c.Pos()
			_, err = cursor.LimbSlice[felt](&c)
			require.ErrorIs(t, err, cursor.ErrDepth, "only a level for the slice is left")
			require.Equal(t, pos, c.Pos())
		})
	}

	t.Run("an empty slice needs only a level of its own", func(t *testing.T) {
		c := cursor.NewCursor(data(limit-1, 0x80))
		openLevels(t, &c, limit-1)

		got, err := cursor.LimbSlice[felt](&c)
		require.NoError(t, err)
		require.Empty(t, got)
	})
}
