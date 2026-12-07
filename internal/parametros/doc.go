// Package parametros guarda los parámetros operativos de catalogos.
//
// Hoy tiene dos, globales y de valor único: el umbral de frescura de la posición
// GPS (DEC-159 #16.12, tabla umbral_frescura, ver 0013) y el tiempo de alerta de
// pérdida de señal (DEC-166 #5, tabla umbral_alerta_sin_senal, ver 0017). Cada
// cambio publica además parametro.cambiado (E2-T14).
//
// Los parámetros POR CLIENTE y tipo de ruta (umbral de SIN_SEÑAL, umbral de
// estadía prolongada) siguen DIFERIDOS A V2 (ADR 20, DEC-038): su forma está
// bloqueada por ADR 5 (dimensión real cliente vs ruta sin cerrar). Cuando se
// levanten tendrán su propia tabla `parametro_operativo`.
package parametros
