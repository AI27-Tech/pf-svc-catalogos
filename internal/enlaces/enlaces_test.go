package enlaces

import (
	"errors"
	"testing"
	"time"
)

func TestValidarVehicleID(t *testing.T) {
	validos := []string{"1", "abc", "12345678", "a-b_c.d", "ñandú", "𝒳"}
	for _, s := range validos {
		if err := ValidarVehicleID(s); err != nil {
			t.Errorf("%q: %v; quiere válido", s, err)
		}
	}
	invalidos := map[string]string{
		"vacío": "", "espacio": " ", "interno": "a b", "tab": "a\tb", "salto": "a\nb",
		"NBSP": "a\u00a0b", "NBSP solo": "\u00a0", "em space": "\u2003", "ideográfico": "a\u3000b",
		"NEL": "\u0085", "BOM": "\ufeffx", "NUL": "a\x00b", "UTF-8 inválido": "a\xffb",
		"separador de línea": "a\u2028b",
	}
	for nombre, s := range invalidos {
		if err := ValidarVehicleID(s); !errors.Is(err, ErrVehicleIDInvalido) {
			t.Errorf("%s (%q): %v; quiere ErrVehicleIDInvalido", nombre, s, err)
		}
	}
}

// El intervalo [desde, hasta) nunca queda vacío ni invertido, aunque el reloj no
// avance o retroceda respecto de la apertura.
func TestInstanteDeCierre(t *testing.T) {
	desde := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	casos := []struct {
		nombre string
		ahora  time.Time
		quiere time.Time
	}{
		{"después", desde.Add(time.Hour), desde.Add(time.Hour)},
		{"igual", desde, desde.Add(time.Microsecond)},
		{"antes", desde.Add(-time.Hour), desde.Add(time.Microsecond)},
		{"trunca a µs", desde.Add(time.Second + 999*time.Nanosecond), desde.Add(time.Second)},
	}
	for _, c := range casos {
		if got := instanteDeCierre(c.ahora, desde); !got.Equal(c.quiere) {
			t.Errorf("%s: %v; quiere %v", c.nombre, got, c.quiere)
		}
	}
}
