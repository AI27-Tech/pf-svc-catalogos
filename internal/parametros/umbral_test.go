package parametros

import (
	"context"
	"errors"
	"testing"

	catclient "github.com/AI27-Tech/pf-pkg-contracts/packages/api-client-go/catalogos"
)

// TestFijar_RechazaFueraDeRango (< 1 o > int32): la validación ocurre antes de tocar la base
// (db nil: si llegara a usarla, la prueba entraría en pánico).
func TestFijar_RechazaFueraDeRango(t *testing.T) {
	r := &Repositorio{}
	for _, n := range []int{0, -1, -300, 2147483648} {
		_, err := r.Fijar(context.Background(), catclient.UmbralFrescuraEntrada{UmbralSegundos: n})
		if !errors.Is(err, ErrUmbralInvalido) {
			t.Errorf("umbral %d: err = %v; quiere ErrUmbralInvalido", n, err)
		}
	}
}

// TestFijarAlerta_RechazaFueraDeRango: misma validación que frescura, antes de la base.
func TestFijarAlerta_RechazaFueraDeRango(t *testing.T) {
	r := &Repositorio{}
	for _, n := range []int{0, -1, 2147483648} {
		_, err := r.FijarAlerta(context.Background(), catclient.UmbralAlertaSinSenalEntrada{UmbralSegundos: n})
		if !errors.Is(err, ErrUmbralInvalido) {
			t.Errorf("alerta %d: err = %v; quiere ErrUmbralInvalido", n, err)
		}
	}
}
