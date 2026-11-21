// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import android.content.Context;
import android.content.SharedPreferences;
import android.security.keystore.KeyGenParameterSpec;
import android.security.keystore.KeyProperties;

import dev.kinherd.app.pair.TokenVault;

import java.nio.charset.StandardCharsets;
import java.security.KeyStore;
import java.util.Base64;

import javax.crypto.Cipher;
import javax.crypto.KeyGenerator;
import javax.crypto.SecretKey;
import javax.crypto.spec.GCMParameterSpec;

/**
 * The node token from pairing, encrypted with AES-256-GCM under a non-exportable key in the Android Keystore and
 * kept in app-private SharedPreferences (never in gateway.conf, which sits on adb-readable external storage). No
 * library needed (androidx EncryptedSharedPreferences is deprecated and would pull in Tink). If the key is lost
 * (e.g. a restored backup on another device; backups are disabled anyway) the token reads as absent and the node
 * must be paired again.
 */
final class KeystoreTokenVault implements TokenVault {
    private static final String ALIAS = "kinherd-node-token", PREFS = "vault", KEY = "nodeToken", PIN = "hubPin";
    private final SharedPreferences prefs;

    KeystoreTokenVault(Context ctx) { prefs = ctx.getApplicationContext().getSharedPreferences(PREFS, Context.MODE_PRIVATE); }

    private static SecretKey key() throws Exception {
        KeyStore ks = KeyStore.getInstance("AndroidKeyStore");
        ks.load(null);
        if (ks.containsAlias(ALIAS)) return ((KeyStore.SecretKeyEntry) ks.getEntry(ALIAS, null)).getSecretKey();
        KeyGenerator g = KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, "AndroidKeyStore");
        g.init(new KeyGenParameterSpec.Builder(ALIAS, KeyProperties.PURPOSE_ENCRYPT | KeyProperties.PURPOSE_DECRYPT)
                .setBlockModes(KeyProperties.BLOCK_MODE_GCM).setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
                .setKeySize(256).build());
        return g.generateKey();
    }

    @Override public synchronized String get() {
        String v = prefs.getString(KEY, null);
        if (v == null) return null;
        try {
            byte[] all = Base64.getDecoder().decode(v);
            Cipher c = Cipher.getInstance("AES/GCM/NoPadding");
            c.init(Cipher.DECRYPT_MODE, key(), new GCMParameterSpec(128, all, 0, 12));
            return new String(c.doFinal(all, 12, all.length - 12), StandardCharsets.UTF_8);
        } catch (Exception e) {
            return null;
        }
    }

    @Override public synchronized void put(String token) {
        try {
            Cipher c = Cipher.getInstance("AES/GCM/NoPadding");
            c.init(Cipher.ENCRYPT_MODE, key());
            byte[] iv = c.getIV(), ct = c.doFinal(token.getBytes(StandardCharsets.UTF_8));
            byte[] all = new byte[iv.length + ct.length];
            System.arraycopy(iv, 0, all, 0, iv.length);
            System.arraycopy(ct, 0, all, iv.length, ct.length);
            if (!prefs.edit().putString(KEY, Base64.getEncoder().encodeToString(all)).commit()) throw new IllegalStateException("cannot save the token");
        } catch (RuntimeException e) {
            throw e;
        } catch (Exception e) {
            throw new IllegalStateException("cannot encrypt the node token: " + e.getMessage(), e);
        }
    }

    /** The hub pin is not secret, only its integrity matters: app-private prefs, which nothing else can write. */
    @Override public synchronized String pin() { return prefs.getString(PIN, null); }

    @Override public synchronized void setPin(String pinJson) {
        if (!prefs.edit().putString(PIN, pinJson).commit()) throw new IllegalStateException("cannot save the hub pin");
    }

    @Override public synchronized void clear() { prefs.edit().remove(KEY).remove(PIN).commit(); }
}
