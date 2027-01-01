// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.config;

import org.json.JSONException;

import java.util.regex.Matcher;
import java.util.regex.Pattern;

/** gateway.conf is unusable (the message says what to fix); the service shows it as status and does not serve. */
public final class ConfigException extends Exception {
    private static final Pattern AT = Pattern.compile(" at character (\\d{1,9}) of ");

    public ConfigException(String message) { super(message); }

    /**
     * gateway.conf does not parse. Android puts the whole input, tokens included, into the text of a JSONException, and
     * this message goes to the screen and the log: only the position is taken from it.
     */
    static ConfigException notJson(JSONException e) {
        Matcher m = AT.matcher(String.valueOf(e.getMessage()));
        return new ConfigException("gateway.conf is not valid JSON" + (m.find() ? " (at character " + m.group(1) + " of the file)" : ""));
    }
}
