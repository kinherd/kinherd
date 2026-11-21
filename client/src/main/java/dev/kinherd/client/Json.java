// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.client;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.util.ArrayList;
import java.util.List;

/** Parses the gateway's JSON answers (shared by the IPC and HTTPS transports). */
final class Json {
    private Json() {}

    /** Throws {@link GatewayException} when {@code o} is the API's error object. */
    static void checkError(JSONObject o, int status) throws GatewayException {
        JSONObject e = o.optJSONObject("error");
        if (e != null && status == 402) throw new PaymentRequiredException(e.optString("code", "payment_required"), e.optString("message", ""));
        if (e != null) throw new GatewayException(e.optString("code", "error"), status, e.optString("message", ""));
    }

    static JSONObject parse(String body, int status) throws GatewayException {
        if (body == null) throw new GatewayException("protocol", status, "empty answer");
        try {
            JSONObject o = new JSONObject(body);
            checkError(o, status);
            if (status >= 400) throw new GatewayException("http_" + status, status, "gateway answered " + status);
            return o;
        } catch (JSONException e) {
            throw new GatewayException("protocol", status, "answer is not JSON: " + e.getMessage());
        }
    }

    static Result result(String body, int status, Path path, String gateway) throws GatewayException {
        JSONObject o = parse(body, status);
        try {
            JSONObject model = o.getJSONObject("model"), out = o.getJSONObject("output");
            float[] emb = null;
            List<Result.Label> labels = null;
            JSONArray e = out.optJSONArray("embedding");
            if (e != null) {
                emb = new float[e.length()];
                for (int i = 0; i < emb.length; i++) emb[i] = (float) e.getDouble(i);
            } else {
                JSONArray l = out.getJSONArray("labels");
                labels = new ArrayList<>();
                for (int i = 0; i < l.length(); i++) {
                    JSONObject x = l.getJSONObject(i);
                    labels.add(new Result.Label(x.getString("label"), (float) x.getDouble("score")));
                }
            }
            Result r = new Result(emb, labels, model.getString("id"), model.optString("version", ""), str(o, "backend"), str(o, "servedBy"),
                    str(o, "via"), path, gateway, o.optLong("ms", 0));
            String served = str(o, "path"); // the hub's path indicator (docs/SERVER.md); IPC is the same device
            r = r.servedOn(served != null ? served : path == Path.IPC ? Result.PATH_IPC : null);
            if (!o.has("price") && !o.has("charged")) return r;
            Object p = o.opt("price");
            Double price = p instanceof JSONObject && ((JSONObject) p).has("credits") ? ((JSONObject) p).optDouble("credits")
                    : p instanceof Number ? ((Number) p).doubleValue() : null;
            return r.market(price, o.opt("charged") instanceof Number ? ((Number) o.opt("charged")).doubleValue() : null);
        } catch (JSONException x) {
            throw new GatewayException("protocol", status, "unexpected run answer: " + x.getMessage());
        }
    }

    static List<ModelInfo> models(String body, int status, Path path, String gateway) throws GatewayException {
        JSONObject o = parse(body, status);
        JSONArray a = o.optJSONArray("models");
        if (a == null) throw new GatewayException("protocol", status, "answer has no \"models\" list");
        List<ModelInfo> out = new ArrayList<>();
        for (int i = 0; i < a.length(); i++) {
            JSONObject m = a.optJSONObject(i);
            if (m != null && !m.optString("id").isEmpty()) out.add(ModelInfo.fromJson(m, path, gateway));
        }
        return out;
    }

    private static String str(JSONObject o, String k) { return o.isNull(k) ? null : o.optString(k, null); }
}
