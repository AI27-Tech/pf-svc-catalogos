-- 0013_umbral_frescura.sql — umbral de frescura de la posición GPS (DEC-159
-- #16.12). Contrato tracer.52: obtenerUmbralFrescura / fijarUmbralFrescura.
--
-- Pasados `umbral_segundos` desde `located_at`, la posición se considera
-- `stale`. El valor inicial es 300 s (5 minutos): propuesta aceptada por el
-- Lead, no un valor medido.
--
-- Decisión de forma: UNA fila con el valor vigente, SIN versionado por
-- vigencia (P8). P8 protege entidades de negocio que se consultan "a una
-- fecha" (contrato, SLA, vehículo). Este parámetro es global, el contrato no
-- expone `version` ni `a_fecha`, y nadie necesita saber qué umbral regía
-- ayer: la posición se evalúa contra el umbral de ahora. La trazabilidad de
-- cada cambio queda en el evento `catalogo.actualizado` (outbox). `version`
-- solo ordena esos eventos. Si el parámetro pasa a ser por cliente o ruta
-- (internal/parametros, diferido a V2, ADR 5), esta tabla no se extiende: se
-- crea `parametro_operativo` con su dimensión.
--
-- Va DESPUÉS de 0002 (que retiró los privilegios por defecto): los GRANT van
-- en 0014. Idempotente.
CREATE TABLE IF NOT EXISTS catalogos.umbral_frescura (
  -- Fila única: la PK booleana con CHECK impide una segunda fila.
  id              BOOLEAN     PRIMARY KEY DEFAULT true CHECK (id),
  umbral_segundos INTEGER     NOT NULL CHECK (umbral_segundos >= 1),
  version         INTEGER     NOT NULL DEFAULT 1,
  actualizado_en  TIMESTAMPTZ NOT NULL DEFAULT now()
);

INSERT INTO catalogos.umbral_frescura (id, umbral_segundos)
VALUES (true, 300)
ON CONFLICT (id) DO NOTHING;
