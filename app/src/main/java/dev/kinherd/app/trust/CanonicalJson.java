// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.trust;

import java.math.BigDecimal;
import java.math.MathContext;
import java.math.RoundingMode;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.TreeMap;

/**
 * Strict JSON parser and the canonical form that recipe and package signatures cover (RFC 8785 / JCS style, the
 * same rules as the hub's {@code server/internal/signing}): object keys sorted by UTF-16 code units at every level,
 * no insignificant whitespace, UTF-8, strings escaped only where JSON requires it ({@code \" \\ \b \f \n \r \t},
 * other control characters as lowercase six-character u-escapes, everything else literal), numbers in the ECMAScript
 * shortest round-trip form ({@code 1.0 → 1}, {@code 1e3 → 1000}, {@code 1e21 → 1e+21}, {@code -0 → 0}).
 *
 * <p>Parsed values: objects are {@code LinkedHashMap<String,Object>} (input order kept), arrays
 * {@code ArrayList<Object>}, strings {@code String}, numbers {@link Num} (the literal text is kept), booleans
 * {@code Boolean}, null {@link #NULL}. Duplicate keys, trailing data and nesting deeper than 64 are rejected, so a
 * document cannot mean one thing to the verifier and another to the reader.
 */
public final class CanonicalJson {
    /** JSON null. */
    public static final Object NULL = new Object() { @Override public String toString() { return "null"; } };
    private static final int MAX_DEPTH = 64;

    private CanonicalJson() {}

    /** A JSON number, keeping the literal it was written as. */
    public static final class Num {
        public final String literal;
        Num(String literal) { this.literal = literal; }
        public double doubleValue() { return Double.parseDouble(literal); }
        @Override public String toString() { return literal; }
        @Override public boolean equals(Object o) { return o instanceof Num && ((Num) o).literal.equals(literal); }
        @Override public int hashCode() { return literal.hashCode(); }
    }

    public static final class JsonException extends Exception {
        public JsonException(String msg) { super(msg); }
    }

    // ---- parsing ----

    public static Object parse(String text) throws JsonException {
        if (text == null) throw new JsonException("no JSON");
        Parser p = new Parser(text);
        p.ws();
        Object v = p.value(0);
        p.ws();
        if (p.i != text.length()) throw new JsonException("trailing data at offset " + p.i);
        return v;
    }

    /** Parses a JSON object. */
    @SuppressWarnings("unchecked")
    public static Map<String, Object> parseObject(String text) throws JsonException {
        Object v = parse(text);
        if (!(v instanceof Map)) throw new JsonException("not a JSON object");
        return (Map<String, Object>) v;
    }

    private static final class Parser {
        final String s;
        int i;
        Parser(String s) { this.s = s; }

        void ws() { while (i < s.length() && (s.charAt(i) == ' ' || s.charAt(i) == '\t' || s.charAt(i) == '\n' || s.charAt(i) == '\r')) i++; }

        JsonException err(String what) { return new JsonException(what + " at offset " + i); }

        Object value(int depth) throws JsonException {
            if (depth > MAX_DEPTH) throw err("nested too deeply");
            if (i >= s.length()) throw err("unexpected end");
            char c = s.charAt(i);
            switch (c) {
                case '{': return object(depth);
                case '[': return array(depth);
                case '"': return string();
                case 't': return word("true", Boolean.TRUE);
                case 'f': return word("false", Boolean.FALSE);
                case 'n': return word("null", NULL);
                default:
                    if (c == '-' || (c >= '0' && c <= '9')) return number();
                    throw err("unexpected character '" + c + "'");
            }
        }

        Object word(String w, Object v) throws JsonException {
            if (!s.startsWith(w, i)) throw err("bad literal");
            i += w.length();
            return v;
        }

        Map<String, Object> object(int depth) throws JsonException {
            Map<String, Object> m = new LinkedHashMap<>();
            i++;
            ws();
            if (i < s.length() && s.charAt(i) == '}') { i++; return m; }
            while (true) {
                ws();
                if (i >= s.length() || s.charAt(i) != '"') throw err("expected a key");
                String k = string();
                ws();
                if (i >= s.length() || s.charAt(i) != ':') throw err("expected ':'");
                i++;
                ws();
                Object v = value(depth + 1);
                if (m.containsKey(k)) throw err("duplicate key \"" + k + "\"");
                m.put(k, v);
                ws();
                if (i >= s.length()) throw err("unexpected end");
                char c = s.charAt(i++);
                if (c == '}') return m;
                if (c != ',') throw err("expected ',' or '}'");
            }
        }

        List<Object> array(int depth) throws JsonException {
            List<Object> a = new ArrayList<>();
            i++;
            ws();
            if (i < s.length() && s.charAt(i) == ']') { i++; return a; }
            while (true) {
                ws();
                a.add(value(depth + 1));
                ws();
                if (i >= s.length()) throw err("unexpected end");
                char c = s.charAt(i++);
                if (c == ']') return a;
                if (c != ',') throw err("expected ',' or ']'");
            }
        }

        String string() throws JsonException {
            i++; // opening quote
            StringBuilder b = new StringBuilder();
            while (true) {
                if (i >= s.length()) throw err("unterminated string");
                char c = s.charAt(i++);
                if (c == '"') return b.toString();
                if (c < 0x20) throw err("control character in string");
                if (c != '\\') { b.append(c); continue; }
                if (i >= s.length()) throw err("unterminated escape");
                char e = s.charAt(i++);
                switch (e) {
                    case '"': b.append('"'); break;
                    case '\\': b.append('\\'); break;
                    case '/': b.append('/'); break;
                    case 'b': b.append('\b'); break;
                    case 'f': b.append('\f'); break;
                    case 'n': b.append('\n'); break;
                    case 'r': b.append('\r'); break;
                    case 't': b.append('\t'); break;
                    case 'u':
                        if (i + 4 > s.length()) throw err("bad \\u escape");
                        int cp = 0;
                        for (int k = 0; k < 4; k++) {
                            int d = Character.digit(s.charAt(i++), 16);
                            if (d < 0) throw err("bad \\u escape");
                            cp = cp * 16 + d;
                        }
                        b.append((char) cp);
                        break;
                    default: throw err("bad escape \\" + e);
                }
            }
        }

        Num number() throws JsonException {
            int st = i;
            if (s.charAt(i) == '-') i++;
            if (i >= s.length()) throw err("bad number");
            if (s.charAt(i) == '0') i++;
            else if (s.charAt(i) >= '1' && s.charAt(i) <= '9') digits();
            else throw err("bad number");
            if (i < s.length() && s.charAt(i) == '.') { i++; if (digits() == 0) throw err("bad number"); }
            if (i < s.length() && (s.charAt(i) == 'e' || s.charAt(i) == 'E')) {
                i++;
                if (i < s.length() && (s.charAt(i) == '+' || s.charAt(i) == '-')) i++;
                if (digits() == 0) throw err("bad number");
            }
            String lit = s.substring(st, i);
            if (Double.isInfinite(Double.parseDouble(lit))) throw err("number out of range");
            return new Num(lit);
        }

        int digits() {
            int st = i;
            while (i < s.length() && s.charAt(i) >= '0' && s.charAt(i) <= '9') i++;
            return i - st;
        }
    }

    // ---- canonical output ----

    /** Canonical text of a parsed value (or of plain Java values: Map, List, String, Number, Boolean, null). */
    public static String write(Object v) {
        StringBuilder b = new StringBuilder();
        write(b, v);
        return b.toString();
    }

    /** The bytes a signature covers: the canonical UTF-8 of {@code doc} without its top-level {@code "signature"}. */
    public static byte[] signedBytes(Map<String, Object> doc) {
        Map<String, Object> rest = new LinkedHashMap<>(doc);
        rest.remove("signature");
        return write(rest).getBytes(StandardCharsets.UTF_8);
    }

    @SuppressWarnings("unchecked")
    private static void write(StringBuilder b, Object v) {
        if (v == null || v == NULL) b.append("null");
        else if (v instanceof Boolean) b.append(((Boolean) v) ? "true" : "false");
        else if (v instanceof String) string(b, (String) v);
        else if (v instanceof Num) b.append(number(((Num) v).doubleValue()));
        else if (v instanceof Number) b.append(number(((Number) v).doubleValue()));
        else if (v instanceof Map) {
            TreeMap<String, Object> sorted = new TreeMap<>((Map<String, Object>) v); // String.compareTo = UTF-16 code units
            b.append('{');
            boolean first = true;
            for (Map.Entry<String, Object> e : sorted.entrySet()) {
                if (!first) b.append(',');
                first = false;
                string(b, e.getKey());
                b.append(':');
                write(b, e.getValue());
            }
            b.append('}');
        } else if (v instanceof List) {
            b.append('[');
            boolean first = true;
            for (Object e : (List<Object>) v) {
                if (!first) b.append(',');
                first = false;
                write(b, e);
            }
            b.append(']');
        } else throw new IllegalArgumentException("not a JSON value: " + v.getClass().getName());
    }

    private static void string(StringBuilder b, String s) {
        b.append('"');
        for (int i = 0; i < s.length(); i++) {
            char c = s.charAt(i);
            switch (c) {
                case '"': b.append("\\\""); break;
                case '\\': b.append("\\\\"); break;
                case '\b': b.append("\\b"); break;
                case '\f': b.append("\\f"); break;
                case '\n': b.append("\\n"); break;
                case '\r': b.append("\\r"); break;
                case '\t': b.append("\\t"); break;
                default:
                    if (c < 0x20) b.append(String.format("\\u%04x", (int) c));
                    else b.append(c);
            }
        }
        b.append('"');
    }

    /**
     * ECMAScript Number::toString (RFC 8785 §3.2.2.3), computed with BigDecimal so it does not depend on the
     * platform's {@code Double.toString}: the shortest digit string that round-trips, plain notation for
     * 1e-6 ≤ |x| &lt; 1e21, otherwise {@code d.ddde±n}.
     */
    static String number(double d) {
        if (Double.isNaN(d) || Double.isInfinite(d)) throw new IllegalArgumentException("NaN and Infinity are not JSON");
        if (d == 0) return "0";
        String sign = d < 0 ? "-" : "";
        double a = Math.abs(d);
        BigDecimal exact = new BigDecimal(a), best = null;
        for (int p = 1; p <= 17 && best == null; p++) {
            BigDecimal r = exact.round(new MathContext(p, RoundingMode.HALF_EVEN));
            if (r.doubleValue() == a) { best = r; break; }
            BigDecimal ulp = r.ulp(); // the neighbours can round-trip when the value sits next to a power of two
            for (BigDecimal c : new BigDecimal[]{r.subtract(ulp), r.add(ulp)})
                if (c.signum() > 0 && c.doubleValue() == a && (best == null || c.subtract(exact).abs().compareTo(best.subtract(exact).abs()) < 0)) best = c;
        }
        if (best == null) best = exact;
        best = best.stripTrailingZeros();
        String digits = best.unscaledValue().toString();
        int k = digits.length(), n = k - best.scale(); // value = 0.digits × 10^n
        StringBuilder o = new StringBuilder(sign);
        if (k <= n && n <= 21) { o.append(digits); for (int z = 0; z < n - k; z++) o.append('0'); }
        else if (0 < n && n <= 21) o.append(digits, 0, n).append('.').append(digits, n, k);
        else if (-6 < n && n <= 0) { o.append("0."); for (int z = 0; z < -n; z++) o.append('0'); o.append(digits); }
        else {
            int e = n - 1;
            o.append(digits.charAt(0));
            if (k > 1) o.append('.').append(digits, 1, k);
            o.append('e').append(e < 0 ? '-' : '+').append(Math.abs(e));
        }
        return o.toString();
    }
}
