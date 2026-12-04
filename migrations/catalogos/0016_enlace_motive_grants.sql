-- 0016_enlace_motive_grants.sql — privilegio mínimo de la tabla de 0015.
-- Mismo criterio que 0004: una vigencia nueva es un INSERT y cerrarla es un
-- UPDATE restringido a las columnas del cierre (vigente_hasta y causa_cierre);
-- nada más se reescribe y DELETE no se otorga (P8). Acotado a su tabla: no
-- revoca ni otorga nada sobre las demás (0002 ya partió de cero). Ningún GRANT
-- fuera de svc_catalogos (I1). Idempotente: reaplicarla deja el mismo estado.
GRANT SELECT, INSERT                         ON catalogos.enlace_motive TO svc_catalogos;
GRANT UPDATE (vigente_hasta, causa_cierre)   ON catalogos.enlace_motive TO svc_catalogos;
