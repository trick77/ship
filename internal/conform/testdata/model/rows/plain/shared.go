package plain

// SA and SB are filled through one row's Scan handed to two helpers.
type SA struct{ A int }

type SB struct{ A int }

// CA and CB are filled through two func values assigned from each other.
type CA struct{ A int }

type CB struct{ A int }

func shared(s scanner) (sa SA, sb SB, ca CA, cb CB, err error) {
	scan := s.Scan
	if err = scanA(scan, &sa); err != nil {
		return
	}
	if err = scanB(scan, &sb); err != nil {
		return
	}
	var f, g func(...any) error
	g = f
	f = g
	f = s.Scan
	if err = f(&ca.A); err != nil {
		return
	}
	err = g(&cb.A)
	return
}

func scanA(scan func(...any) error, a *SA) error { return scan(&a.A) }

func scanB(scan func(...any) error, b *SB) error { return scan(&b.A) }
