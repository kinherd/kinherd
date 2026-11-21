// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

/** Screen-to-screen navigation, implemented by the activity. */
public interface Navigator {
    void openPair();
    void openSettings();
    void openModel(String modelId);
    void openLicences();
    void back();
}
