// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import android.graphics.Bitmap;
import android.os.Bundle;
import android.os.Handler;
import android.os.Looper;
import android.view.LayoutInflater;
import android.view.View;
import android.view.ViewGroup;
import android.widget.ImageView;
import android.widget.TextView;

import androidx.activity.OnBackPressedCallback;
import androidx.annotation.NonNull;
import androidx.annotation.Nullable;

import com.google.zxing.BarcodeFormat;
import com.google.zxing.EncodeHintType;
import com.google.zxing.common.BitMatrix;
import com.google.zxing.qrcode.QRCodeWriter;

import java.util.Map;
import java.util.Objects;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;

import dev.kinherd.app.GatewayActions;
import dev.kinherd.app.R;

/**
 * (2b) Device authorization: a large user code, the approval URL, a QR shortcut to that URL, and the live polling
 * state with the code's remaining lifetime. Back or Cancel stops the polling.
 */
public final class DeviceCodeFragment extends BaseFragment {
    private static final ExecutorService QR = Executors.newSingleThreadExecutor(r -> { Thread t = new Thread(r, "qr"); t.setDaemon(true); return t; });

    private final Handler h = new Handler(Looper.getMainLooper());
    private View requesting, failed, codeGroup;
    private TextView requestingText, userCode, url, pollText, expiresText, failedText, failedDetails;
    private ImageView qr;
    private String qrFor;
    private PairingProgress last = PairingProgress.IDLE;
    private final Runnable countdown = this::updateCountdown;

    @Override public View onCreateView(@NonNull LayoutInflater inf, @Nullable ViewGroup parent, @Nullable Bundle saved) {
        return inf.inflate(R.layout.fragment_device_code, parent, false);
    }

    @Override public void onViewCreated(@NonNull View v, @Nullable Bundle saved) {
        requesting = v.findViewById(R.id.requesting_group);
        failed = v.findViewById(R.id.failed_group);
        codeGroup = v.findViewById(R.id.code_group);
        requestingText = v.findViewById(R.id.requesting_text);
        userCode = v.findViewById(R.id.user_code);
        url = v.findViewById(R.id.verification_url);
        pollText = v.findViewById(R.id.poll_text);
        expiresText = v.findViewById(R.id.expires_text);
        failedText = v.findViewById(R.id.failed_text);
        failedDetails = v.findViewById(R.id.failed_details);
        qr = v.findViewById(R.id.qr);
        super.onViewCreated(v, saved);
        View.OnClickListener cancel = x -> GatewayActions.cancelPairing();
        v.findViewById(R.id.cancel_button).setOnClickListener(cancel);
        v.findViewById(R.id.requesting_cancel).setOnClickListener(cancel);
        v.findViewById(R.id.retry_button).setOnClickListener(x -> {
            if (last.hub != null) GatewayActions.pairWithDeviceCode(requireContext(), last.hub);
        });
        v.findViewById(R.id.back_button).setOnClickListener(x -> GatewayActions.dismissPairing());
        requireActivity().getOnBackPressedDispatcher().addCallback(getViewLifecycleOwner(), new OnBackPressedCallback(true) {
            @Override public void handleOnBackPressed() {
                if (last.inFlight()) GatewayActions.cancelPairing(); else GatewayActions.dismissPairing();
            }
        });
    }

    @Override protected void render(UiState s) {
        PairingProgress p = s.pairing;
        if (!p.deviceFlow) return; // leaving this screen
        boolean phaseChanged = p.phase != last.phase;
        last = p;
        Ui.visible(requesting, p.phase == PairingProgress.Phase.REQUESTING_CODE);
        Ui.visible(codeGroup, p.phase == PairingProgress.Phase.SHOWING_CODE);
        Ui.visible(failed, p.phase == PairingProgress.Phase.FAILED);
        switch (p.phase) {
            case REQUESTING_CODE:
                requestingText.setText(getString(R.string.device_code_requesting, Formatters.host(p.hub)));
                if (phaseChanged) requireView().findViewById(R.id.requesting_cancel).requestFocus();
                break;
            case SHOWING_CODE:
                String code = Formatters.userCode(p.userCode);
                userCode.setText(code);
                userCode.setContentDescription(spell(code));
                url.setText(Formatters.urlForDisplay(p.verificationUrl));
                url.setContentDescription(p.verificationUrl);
                pollText.setText(R.string.device_code_waiting);
                qr(p.verificationUrlComplete != null && !p.verificationUrlComplete.isEmpty() ? p.verificationUrlComplete : p.verificationUrl);
                updateCountdown();
                if (phaseChanged) requireView().findViewById(R.id.cancel_button).requestFocus();
                break;
            case FAILED:
                Problems.Pairing k = Problems.pairing(p.error);
                failedText.setText(Texts.pairingProblem(requireContext(), k));
                failedDetails.setText(p.error == null ? null : getString(R.string.details_prefix, p.error));
                if (phaseChanged) requireView().findViewById(R.id.retry_button).requestFocus();
                break;
            default:
                break;
        }
    }

    /** "K7TQ-3MZA" read out letter by letter by TalkBack. */
    private static String spell(String code) {
        StringBuilder b = new StringBuilder();
        for (char c : code.toCharArray()) if (c != '-') b.append(c).append(' ');
        return b.toString().trim();
    }

    private void updateCountdown() {
        h.removeCallbacks(countdown);
        if (getView() == null || last.phase != PairingProgress.Phase.SHOWING_CODE) return;
        long left = last.expiresAtMs - System.currentTimeMillis();
        // "Checking every 5 s · code expires in 14:18": wraps at the dot, never inside "5 s" or the clock.
        expiresText.setText(left > 0 ? getString(R.string.device_code_checking, Math.max(1, last.intervalSec), Formatters.countdown(left))
                : getString(R.string.device_code_expired));
        if (left > 0) h.postDelayed(countdown, 1000 - (System.currentTimeMillis() % 1000)); // a visible clock: local, cheap
    }

    private void qr(String content) {
        if (content == null || Objects.equals(content, qrFor)) return;
        qrFor = content;
        int size = getResources().getDimensionPixelSize(R.dimen.qr_size);
        QR.execute(() -> {
            Bitmap bmp = encode(content, size);
            h.post(() -> { if (getView() != null && content.equals(qrFor)) { qr.setImageBitmap(bmp); Ui.visible(qr, bmp != null); } });
        });
    }

    static Bitmap encode(String content, int size) {
        try {
            BitMatrix m = new QRCodeWriter().encode(content, BarcodeFormat.QR_CODE, size, size, Map.of(EncodeHintType.MARGIN, 1));
            int w = m.getWidth(), hgt = m.getHeight();
            int[] px = new int[w * hgt];
            for (int y = 0; y < hgt; y++) for (int x = 0; x < w; x++) px[y * w + x] = m.get(x, y) ? 0xFF000000 : 0xFFFFFFFF;
            return Bitmap.createBitmap(px, w, hgt, Bitmap.Config.ARGB_8888);
        } catch (Exception e) {
            return null;
        }
    }

    @Override public void onDestroyView() {
        h.removeCallbacksAndMessages(null);
        qrFor = null;
        super.onDestroyView();
    }
}
