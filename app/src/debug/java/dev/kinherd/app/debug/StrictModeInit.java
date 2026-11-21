// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.debug;

import android.content.ContentProvider;
import android.content.ContentValues;
import android.database.Cursor;
import android.net.Uri;
import android.os.StrictMode;

/**
 * Debug builds only: turns on StrictMode's leaked-closeable detection at process start (a provider is created before
 * any service or activity), so a stream, socket or Deflater that is never closed is logged with the stack that opened
 * it ({@code adb logcat -s StrictMode}) instead of CloseGuard's bare "A resource failed to call end.".
 */
public final class StrictModeInit extends ContentProvider {
    @Override public boolean onCreate() {
        StrictMode.setVmPolicy(new StrictMode.VmPolicy.Builder().detectLeakedClosableObjects().detectLeakedSqlLiteObjects().penaltyLog().build());
        return true;
    }

    @Override public Cursor query(Uri uri, String[] p, String s, String[] a, String o) { return null; }
    @Override public String getType(Uri uri) { return null; }
    @Override public Uri insert(Uri uri, ContentValues v) { return null; }
    @Override public int delete(Uri uri, String s, String[] a) { return 0; }
    @Override public int update(Uri uri, ContentValues v, String s, String[] a) { return 0; }
}
