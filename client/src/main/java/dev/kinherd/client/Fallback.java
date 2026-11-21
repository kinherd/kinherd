// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.client;

import android.graphics.Bitmap;

/**
 * App-supplied last resort when no gateway can serve a model, for example the app's own bundled model. Build the
 * answer with {@link Result#ofEmbedding} or {@link Result#ofLabels}; the client marks it {@link Path#FALLBACK}.
 * Called on the caller's (background) thread.
 */
public interface Fallback {
    Result run(String modelId, Bitmap bitmap) throws Exception;
}
