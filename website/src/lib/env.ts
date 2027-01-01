// SPDX-License-Identifier: Apache-2.0

/** Set PUBLIC_SKIP_MODEL=1 to hide the in-browser model (CI without the model file). */
export const SKIP_MODEL: boolean = import.meta.env?.PUBLIC_SKIP_MODEL === '1';
