// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.sealing;

import java.io.File;
import java.io.IOException;
import java.nio.file.Files;
import java.security.GeneralSecurityException;
import java.security.KeyPairGenerator;
import java.security.KeyStore;
import java.security.PrivateKey;
import java.security.SecureRandom;
import java.security.Signature;
import java.security.cert.Certificate;
import java.security.spec.ECGenParameterSpec;

/**
 * The node's sealing device key (docs/E2E.md §2, §10).
 *
 * <p>Preferred: an EC P-256 key in the Android Keystore ({@code es256}), non-exportable, generated with an
 * attestation challenge so its Key Attestation chain ({@link #attestationChain}) can later be sent as
 * {@code device.attestation} and verified by the hub and clients. P-256 signing keys are in the Keystore on every API
 * level we support (minSdk 30); the job key itself stays a software X25519 key, because Keystore X25519 agreement
 * needs API 31+ and KeyMint 2 (Android 13 devices), and a key the app can use for agreement in its own process gives
 * no more protection than one in memory (MARKETPLACE-PRIVACY.md §4).
 *
 * <p>Fallback, only when the Keystore key was never created (no Keystore at all, or generating the key failed on
 * first use, as on some TV boxes): an Ed25519 seed in the app's private storage ({@code sealing-device.key}, readable
 * only by the app's uid, excluded from backups and device transfer by {@code data_extraction_rules.xml}). Once a
 * Keystore key exists the node never falls back silently: a Keystore failure then turns sealing off, so the identity
 * clients pinned cannot quietly turn into a software key. Once the software seed exists it stays in use, for the
 * same reason. The mode is shown in the status text.
 */
public final class DeviceKeys {
    private DeviceKeys() {}

    public static final String ALIAS = "aigw-sealing-device";
    private static final String STORE = "AndroidKeyStore";

    /** Thrown when the Keystore key exists but cannot be used (sealing is then off, never silently software). */
    public static final class KeystoreKeyUnusable extends IOException {
        KeystoreKeyUnusable(Throwable cause) { super("the Keystore sealing key exists but cannot be used: " + cause, cause); }
    }

    /** Whether the Keystore key was ever created (false when there is no Keystore). */
    static boolean keystoreAliasExists() {
        try {
            KeyStore ks = KeyStore.getInstance(STORE);
            ks.load(null);
            return ks.containsAlias(ALIAS);
        } catch (Exception | LinkageError e) {
            return false;
        }
    }

    /** The Keystore key, created on first use; null when the Keystore is unavailable or creating the key failed. */
    public static Sealing.DeviceSigner keystore() {
        try {
            KeyStore ks = KeyStore.getInstance(STORE);
            ks.load(null);
            if (!ks.containsAlias(ALIAS)) {
                KeyPairGenerator g = KeyPairGenerator.getInstance("EC", STORE);
                g.initialize(new android.security.keystore.KeyGenParameterSpec.Builder(ALIAS, android.security.keystore.KeyProperties.PURPOSE_SIGN)
                        .setAlgorithmParameterSpec(new ECGenParameterSpec("secp256r1"))
                        .setDigests(android.security.keystore.KeyProperties.DIGEST_SHA256)
                        // later: a hub-issued challenge, so a fresh chain proves a live key (docs/E2E.md §10)
                        .setAttestationChallenge(Sealing.utf8(ALIAS))
                        .build());
                g.generateKeyPair();
            }
            PrivateKey priv = (PrivateKey) ks.getKey(ALIAS, null);
            byte[] spki = ks.getCertificate(ALIAS).getPublicKey().getEncoded();
            return new Sealing.DeviceSigner() {
                public String alg() { return "es256"; }
                public byte[] publicKey() { return spki.clone(); }
                public byte[] sign(byte[] msg) throws GeneralSecurityException {
                    Signature s = Signature.getInstance("SHA256withECDSA");
                    s.initSign(priv);
                    s.update(msg);
                    return s.sign();
                }
            };
        } catch (Exception | LinkageError e) { // GeneralSecurityException, IOException, ProviderException; no Android on the JVM
            return null;
        }
    }

    /** The Key Attestation chain of the Keystore key (DER, leaf first), or null. Not sent yet (docs/E2E.md §10). */
    public static byte[][] attestationChain() {
        try {
            KeyStore ks = KeyStore.getInstance(STORE);
            ks.load(null);
            Certificate[] chain = ks.getCertificateChain(ALIAS);
            if (chain == null) return null;
            byte[][] out = new byte[chain.length][];
            for (int i = 0; i < chain.length; i++) out[i] = chain[i].getEncoded();
            return out;
        } catch (Exception e) {
            return null;
        }
    }

    /** The software fallback: an Ed25519 seed in {@code dir/sealing-device.key}, created on first use. */
    public static Sealing.DeviceSigner software(File dir) throws IOException {
        File f = new File(dir, "sealing-device.key");
        byte[] seed;
        if (f.isFile() && f.length() == 32) {
            seed = Files.readAllBytes(f.toPath());
        } else {
            seed = new byte[32];
            new SecureRandom().nextBytes(seed);
            File tmp = new File(dir, "sealing-device.key.tmp");
            Files.write(tmp.toPath(), seed);
            tmp.setReadable(false, false);
            tmp.setReadable(true, true);
            if (!tmp.renameTo(f)) throw new IOException("could not save " + f);
        }
        return Sealing.ed25519Signer(seed);
    }

    /**
     * The device key: the software seed if one was ever created (it is this node's identity), else the Keystore key
     * (created now if needed), else, only when no Keystore key ever existed, a new software seed. A Keystore key
     * that exists but fails throws {@link KeystoreKeyUnusable}.
     */
    public static Sealing.DeviceSigner load(File privateDir) throws IOException {
        if (softwareSeedExists(privateDir)) return software(privateDir);
        boolean existed = keystoreAliasExists();
        Sealing.DeviceSigner k = keystore();
        if (k != null) return k;
        if (existed) throw new KeystoreKeyUnusable(new IllegalStateException("load failed"));
        return software(privateDir);
    }

    /** The Keystore alias of the per-buyer secret (an HMAC-SHA256 key, docs/E2E.md §3 "Per-buyer keys"). */
    public static final String BUYER_ALIAS = "aigw-sealing-buyers";

    /**
     * The long-term secret per-buyer device keys are derived from ({@link BuyerKeys}), following the device key: for
     * the Keystore device key, a non-exportable HMAC-SHA256 key in the Keystore (created on first use; the app never
     * sees its bytes, only HMACs of pseudonyms); for the software device key, HMAC under its seed (what node-linux
     * does). Null when the Keystore key cannot be made or used: per-buyer keys are then off, never quietly software.
     */
    public static BuyerKeys.Secret buyerSecret(File privateDir, Sealing.DeviceSigner device) {
        if (device == null) return null;
        if ("ed25519".equals(device.alg())) {
            if (!softwareSeedExists(privateDir)) return null;
            try {
                return BuyerKeys.software(Files.readAllBytes(new File(privateDir, "sealing-device.key").toPath()));
            } catch (IOException e) {
                return null;
            }
        }
        try {
            KeyStore ks = KeyStore.getInstance(STORE);
            ks.load(null);
            if (!ks.containsAlias(BUYER_ALIAS)) {
                javax.crypto.KeyGenerator g = javax.crypto.KeyGenerator.getInstance("HmacSHA256", STORE);
                g.init(new android.security.keystore.KeyGenParameterSpec.Builder(BUYER_ALIAS, android.security.keystore.KeyProperties.PURPOSE_SIGN)
                        .build());
                g.generateKey();
            }
            javax.crypto.SecretKey key = (javax.crypto.SecretKey) ks.getKey(BUYER_ALIAS, null);
            if (key == null) return null;
            BuyerKeys.Secret s = msg -> {
                javax.crypto.Mac m = javax.crypto.Mac.getInstance("HmacSHA256");
                m.init(key);
                return m.doFinal(msg);
            };
            s.hmac(new byte[1]); // usable now, or off
            return s;
        } catch (Exception | LinkageError e) { // no Keystore (the JVM), or the key cannot be made or used
            return null;
        }
    }

    static boolean softwareSeedExists(File dir) {
        File f = new File(dir, "sealing-device.key");
        return f.isFile() && f.length() == 32;
    }
}
