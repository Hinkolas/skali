package values

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestParseExpandsLikeGodotenv pins the scanner to the parser: each case
// asserts the value godotenv produces and the references the scanner says
// it dropped. A godotenv upgrade that changes expansion fails here.
func TestParseExpandsLikeGodotenv(t *testing.T) {
	t.Parallel()
	cases := []struct {
		line       string
		value      string
		unresolved []string
	}{
		{`A="pa$XYz#rest"`, "paz#rest", []string{"XY"}},
		{`A='pa$XYz#rest'`, "pa$XYz#rest", nil},
		{`A=pa$XYz`, "paz", []string{"XY"}},
		{`A="pa\$XYz"`, "pa$XYz", nil},
		{`A=pa\$XYz`, "pa$XYz", nil},
		{`A="pa$xyz"`, "pa$xyz", nil},
		{`A="$HOME"`, "", []string{"HOME"}},
		{`A="${HOME}/x"`, "/x", []string{"HOME"}},
		{`A=x$ # $COMMENT`, "x$", nil},
		{`A="$ONE$TWO"`, "", []string{"ONE", "TWO"}},
		{`A="a\nb$X"`, "a\nb", []string{"X"}},
		{`export A="$X"`, "", []string{"X"}},
		{`A: $X`, "", []string{"X"}},
		{`A="say \"$X\""`, `say "\`, []string{"X"}}, // godotenv trims the escaped closing quote
		{`A=$`, "$", nil},
	}
	for _, tc := range cases {
		t.Run(tc.line, func(t *testing.T) {
			file, err := Parse([]byte("# leading comment\n\n"+tc.line+"\n"), ".env")
			require.NoError(t, err)
			require.Equal(t, tc.value, file.Values["A"])
			var names []string
			for _, reference := range file.Unresolved {
				require.Equal(t, "A", reference.Key)
				require.Equal(t, 3, reference.Line)
				names = append(names, reference.Name)
			}
			require.Equal(t, tc.unresolved, names)
		})
	}
}

// A reference to a key above it is dotenv's intended expansion; one to a
// key further down still comes out empty.
func TestParseResolvesKeysAboveOnly(t *testing.T) {
	t.Parallel()
	file, err := Parse([]byte("HOST=db\r\nURL=\"postgres://$HOST/$NAME\"\nNAME=app\nPASSWORD='$HOST'\n"), ".env")
	require.NoError(t, err)
	require.Equal(t, "postgres://db/", file.Values["URL"])
	require.Equal(t, []Reference{{Key: "URL", Name: "NAME", Line: 2}}, file.Unresolved)
}

func TestWarningsNameTheKeyAndTheFix(t *testing.T) {
	t.Parallel()
	file, err := Parse([]byte("ROOT_PASSWORD=\"ab$XYzrest#123\"\nTOKEN=\"$A-$B\"\nOK=plain\n"), ".env")
	require.NoError(t, err)
	require.Equal(t, []string{
		`ROOT_PASSWORD (line 1): $XY is not a key defined above it, so it was replaced with nothing; single-quote the value or write \$ to keep a literal dollar sign`,
		`TOKEN (line 2): $A, $B are not keys defined above it, so they were replaced with nothing; single-quote the value or write \$ to keep a literal dollar sign`,
	}, file.Warnings())
}
