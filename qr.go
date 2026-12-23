// QR codes in byte mode, level L, versions 1 to 5: one Reed-Solomon block with up to 106 bytes.
package main

import (
	"errors"
	"fmt"
	"strings"
)

var qrData = []int{19, 34, 55, 80, 108}
var qrEC = []int{7, 10, 15, 20, 26}

func gfMul(a, b byte) byte {
	var r byte
	for ; b > 0; b >>= 1 {
		if b&1 != 0 {
			r ^= a
		}
		hi := a & 0x80
		a <<= 1
		if hi != 0 {
			a ^= 0x1d
		}
	}
	return r
}

func rsRemainder(data []byte, n int) []byte {
	gen := []byte{1}
	root := byte(1)
	for i := 0; i < n; i++ {
		next := make([]byte, len(gen)+1)
		for j, c := range gen {
			next[j] ^= c
			next[j+1] ^= gfMul(c, root)
		}
		gen, root = next, gfMul(root, 2)
	}
	rem := make([]byte, n)
	for _, d := range data {
		f := d ^ rem[0]
		copy(rem, rem[1:])
		rem[n-1] = 0
		for j := range rem {
			rem[j] ^= gfMul(gen[j+1], f)
		}
	}
	return rem
}

func qrMatrix(text string) ([][]bool, error) {
	v := 0
	for v < len(qrData) && len(text) > qrData[v]-2 {
		v++
	}
	if v == len(qrData) {
		return nil, errors.New("too long for QR")
	}
	var bits []bool
	put := func(val, n int) {
		for i := n - 1; i >= 0; i-- {
			bits = append(bits, val>>i&1 == 1)
		}
	}
	put(4, 4)
	put(len(text), 8)
	for _, c := range []byte(text) {
		put(int(c), 8)
	}
	put(0, min(4, qrData[v]*8-len(bits)))
	for len(bits)%8 != 0 {
		bits = append(bits, false)
	}
	for pad := 0xec; len(bits) < qrData[v]*8; pad ^= 0xec ^ 0x11 {
		put(pad, 8)
	}
	data := make([]byte, qrData[v])
	for i, b := range bits {
		if b {
			data[i/8] |= 0x80 >> (i % 8)
		}
	}
	all := append(data, rsRemainder(data, qrEC[v])...)
	n := 21 + 4*v
	m, fixed := make([][]bool, n), make([][]bool, n)
	for i := range m {
		m[i], fixed[i] = make([]bool, n), make([]bool, n)
	}
	set := func(x, y int, on bool) {
		if x >= 0 && y >= 0 && x < n && y < n {
			m[y][x], fixed[y][x] = on, true
		}
	}
	for i := 0; i < n; i++ {
		set(6, i, i%2 == 0)
		set(i, 6, i%2 == 0)
	}
	finder := func(cx, cy int) {
		for dy := -4; dy <= 4; dy++ {
			for dx := -4; dx <= 4; dx++ {
				d := max(dx, -dx, dy, -dy)
				set(cx+dx, cy+dy, d != 2 && d != 4)
			}
		}
	}
	finder(3, 3)
	finder(n-4, 3)
	finder(3, n-4)
	if v > 0 {
		c := n - 7
		for dy := -2; dy <= 2; dy++ {
			for dx := -2; dx <= 2; dx++ {
				set(c+dx, c+dy, max(dx, -dx, dy, -dy) != 1)
			}
		}
	}
	// format info for level L, mask 0
	const format = 0x77C4
	bit := func(i int) bool { return format>>i&1 == 1 }
	for i := 0; i < 6; i++ {
		set(8, i, bit(i))
	}
	set(8, 7, bit(6))
	set(8, 8, bit(7))
	set(7, 8, bit(8))
	for i := 9; i < 15; i++ {
		set(14-i, 8, bit(i))
	}
	for i := 0; i < 8; i++ {
		set(n-1-i, 8, bit(i))
	}
	for i := 8; i < 15; i++ {
		set(8, n-15+i, bit(i))
	}
	set(8, n-8, true)
	i := 0
	for right := n - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		for vert := 0; vert < n; vert++ {
			for j := 0; j < 2; j++ {
				x, y := right-j, vert
				if (right+1)&2 == 0 {
					y = n - 1 - vert
				}
				if fixed[y][x] {
					continue
				}
				on := i < len(all)*8 && all[i/8]>>(7-i%8)&1 == 1
				i++
				m[y][x] = on != ((x+y)%2 == 0)
			}
		}
	}
	return m, nil
}

func qrSVG(text string) (string, error) {
	m, err := qrMatrix(text)
	if err != nil {
		return "", err
	}
	var p strings.Builder
	for y, row := range m {
		for x, on := range row {
			if on {
				fmt.Fprintf(&p, "M%d %dh1v1h-1z", x+4, y+4)
			}
		}
	}
	n := len(m) + 8
	return fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" shape-rendering="crispEdges"><rect width="%d" height="%d" fill="#fff"/><path d="%s" fill="#000"/></svg>`, n, n, n, n, p.String()), nil
}
