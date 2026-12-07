-- 0017_umbral_alerta_sin_senal.sql — tiempo de alerta de pérdida de señal
-- (E2-T14, DEC-166 #5). Contrato tracer.55: obtenerUmbralAlertaSinSenal /
-- fijarUmbralAlertaSinSenal.
--
-- Una unidad en marcha que pasa `umbral_segundos` sin reportar abre la condición
-- SIN_SENAL. Valor inicial 60 s (DEC-166 #4). Misma forma que umbral_frescura
-- (0013): fila única, sin versionado por vigencia (P8); `version` solo ordena los
-- eventos catalogo.actualizado y `actualizado_en` es el `cambiado_en` de
-- parametro.cambiado. Un parámetro con version = 1 nunca se fijó y no se
-- republica al arrancar.
--
-- Los GRANT van en 0018 (0002 retiró los privilegios por defecto). Idempotente.
CREATE TABLE IF NOT EXISTS catalogos.umbral_alerta_sin_senal (
  id              BOOLEAN     PRIMARY KEY DEFAULT true CHECK (id),
  umbral_segundos INTEGER     NOT NULL CHECK (umbral_segundos >= 1),
  version         INTEGER     NOT NULL DEFAULT 1,
  actualizado_en  TIMESTAMPTZ NOT NULL DEFAULT now()
);

INSERT INTO catalogos.umbral_alerta_sin_senal (id, umbral_segundos)
VALUES (true, 60)
ON CONFLICT (id) DO NOTHING;
