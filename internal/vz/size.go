package vz

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

var sizeRE = regexp.MustCompile(`^([0-9]+)\s*([KMGTP]i?B?|B)?$`)

// ParseSize reads a size as Incus writes one: 16GiB, 512MiB, 40GB, or bytes.
// A decimal unit is a power of ten, as it is in Incus.
func ParseSize(s string) (int64, error) {
	m := sizeRE.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0, fmt.Errorf("%q is not a size, such as 16GiB", s)
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%q: %w", s, err)
	}
	unit := strings.TrimSuffix(m[2], "B")
	mult := int64(1)
	if unit != "" {
		pow := strings.Index("KMGTP", unit[:1]) + 1
		base := int64(1000)
		if strings.HasSuffix(unit, "i") {
			base = 1024
		}
		for i := 0; i < pow; i++ {
			mult *= base
		}
	}
	if n > (1<<62)/mult {
		return 0, fmt.Errorf("%q is too large", s)
	}
	return n * mult, nil
}

// FormatSize writes bytes the way rig's notes do: 16GiB.
func FormatSize(n int64) string {
	units := []string{"B", "KiB", "MiB", "GiB", "TiB"}
	i := 0
	for n >= 1024 && n%1024 == 0 && i < len(units)-1 {
		n /= 1024
		i++
	}
	return fmt.Sprintf("%d%s", n, units[i])
}
