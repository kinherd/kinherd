// SPDX-License-Identifier: Apache-2.0

/// <reference types="astro/client" />

interface ImportMetaEnv {
  readonly PUBLIC_HUB_URL?: string;
  readonly PUBLIC_SITE_ON_HUB?: string;
  readonly PUBLIC_SITE_URL?: string;
  readonly PUBLIC_BRAND_NAME?: string;
  readonly PUBLIC_BRAND_WORKING_NAME?: string;
  readonly PUBLIC_CONTACT_EMAIL?: string;
  readonly PUBLIC_LEGAL_ENTITY?: string;
  readonly PUBLIC_LEGAL_ADDRESS?: string;
  readonly PUBLIC_GOVERNING_LAW?: string;
  readonly PUBLIC_REGISTRY_DATA_LICENCE?: string;
  readonly PUBLIC_SKIP_MODEL?: string;
}

interface ImportMeta {
  readonly env: ImportMetaEnv;
}
