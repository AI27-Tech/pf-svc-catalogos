// Package parametros guarda los parámetros operativos de catalogos.
//
// Hoy tiene uno: el umbral de frescura de la posición GPS (DEC-159 #16.12),
// global y de valor único (tabla umbral_frescura, ver 0013).
//
// Los parámetros POR CLIENTE y tipo de ruta (umbral de SIN_SEÑAL, umbral de
// estadía prolongada) siguen DIFERIDOS A V2 (ADR 20, DEC-038): su forma está
// bloqueada por ADR 5 (dimensión real cliente vs ruta sin cerrar). Cuando se
// levanten tendrán su propia tabla `parametro_operativo`.
package parametros
