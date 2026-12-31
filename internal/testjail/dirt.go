package testjail

import (
	"regexp"
	"strings"
)

// Dirt is a text nothing callmeter writes may hold: free text, an email
// address and a secret of every shape. It is put together here, so that no
// source file holds one.
var Dirt = strings.Join([]string{
	"private-text demo@" + "example.test", "sk-" + "inventedinventedinvented",
	"gh" + "p_inventedinventedinvented", "gh" + "o_inventedinventedinvented", "gh" + "u_inventedinventedinvented",
	"gh" + "s_inventedinventedinvented", "gh" + "r_inventedinventedinvented",
	"xox" + "b-inventedinventedinvented", "AKI" + "AINVENTEDINVENTED", "ey" + "JinventedinventedinventedJ",
	"https://x.test/gh" + "p_" + strings.Repeat("invented", 5),
}, " ")

// DirtyToken is a secret alone, in the alphabet of an id.
var DirtyToken = "gh" + "p_" + strings.Repeat("invented", 5)

// literal is a JSON string and what follows it.
var literal = regexp.MustCompile(`"(?:[^"\\]|\\.)*"\s*(:?)`)

// Soiled is one copy of a JSON text for each of its string values, with that
// value replaced by dirt, and one for each object, with a key dirt added.
func Soiled(json, dirt string) []string {
	var all []string
	for _, m := range literal.FindAllStringSubmatchIndex(json, -1) {
		if m[2] == m[3] { // a value
			all = append(all, json[:m[0]]+`"`+dirt+`"`+json[m[1]:])
		} else if strings.HasSuffix(strings.TrimSpace(json[:m[0]]), "{") {
			all = append(all, json[:m[0]]+`"`+dirt+`":"x",`+json[m[0]:])
		}
	}
	return all
}

// SoiledCopies is n copies of lines, every copy of each line that Soiled makes
// in one of them, so that all are read in n files.
func SoiledCopies(lines []string, dirt string, n int) [][]string {
	copies := make([][]string, n)
	for i := range copies {
		copies[i] = append([]string(nil), lines...)
	}
	at := 0
	for i, line := range lines {
		for _, soiled := range Soiled(line, dirt) {
			copies[at%n][i] = soiled // a later one of the same line and copy replaces it: n is over the values of any line
			at++
		}
	}
	return copies
}
