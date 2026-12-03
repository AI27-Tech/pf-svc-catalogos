package parametros

import (
	"context"
	"errors"
	"testing"

	catclient "github.com/AI27-Tech/pf-pkg-contracts/packages/api-client-go/catalogos"
)

// TestFijar_RechazaMenorQueUno: la validación ocurre antes de tocar la base
// (db nil: si llegara a usarla, la prueba entraría en pánico).
func TestFijar_RechazaMenorQueUno(t *testing.T) {
	r := &Repositorio{}
	for _, n := range []int{0, -1, -300} {
		_, err := r.Fijar(context.Background(), catclient.UmbralFrescuraEntrada{UmbralSegundos: n})
		if !errors.Is(err, ErrUmbralInvalido) {
			t.Errorf("umbral %d: err = %v; quiere ErrUmbralInvalido", n, err)
		}
	}
}
