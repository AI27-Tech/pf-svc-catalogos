-- 0019_umbral_alerta_sin_senal_90s.sql — valor inicial del tiempo de alerta de
-- pérdida de señal: de 60 s a 90 s (DEC-170, medición de polling a 15 s en
-- docs/investigacion/motive-medicion-polling-15s.md). 0017 es inmutable.
--
-- Solo cambia la fila que nadie fijó (version = 1 y el 60 sembrado): un valor
-- puesto por PUT, aunque sea 60, no se toca. Cuenta como un cambio real: sube
-- `version` y `actualizado_en` (estrictamente posterior, igual que el PUT), y así
-- el worker republicar-parametros:catalogos publica parametro.cambiado con 90 y un
-- `cambiado_en` posterior al de cualquier consumidor que aún rija con 60.
-- Idempotente: tras el primer cambio version = 2 y la condición ya no se cumple.
UPDATE catalogos.umbral_alerta_sin_senal
   SET umbral_segundos = 90,
       version = version + 1,
       actualizado_en = greatest(now(), actualizado_en + interval '1 microsecond')
 WHERE version = 1 AND umbral_segundos = 60;
