// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import android.Manifest;
import android.content.pm.PackageManager;
import android.os.Bundle;
import android.text.Editable;
import android.view.KeyEvent;
import android.view.LayoutInflater;
import android.view.View;
import android.view.ViewGroup;
import android.view.inputmethod.EditorInfo;
import android.widget.TextView;

import androidx.activity.result.ActivityResultLauncher;
import androidx.activity.result.contract.ActivityResultContracts;
import androidx.annotation.NonNull;
import androidx.annotation.Nullable;

import com.google.android.material.dialog.MaterialAlertDialogBuilder;
import com.google.android.material.snackbar.Snackbar;
import com.google.android.material.textfield.TextInputEditText;
import com.google.android.material.textfield.TextInputLayout;
import com.journeyapps.barcodescanner.ScanContract;
import com.journeyapps.barcodescanner.ScanOptions;

import dev.kinherd.app.GatewayActions;
import dev.kinherd.app.R;

/**
 * (2) Pair. Phones: scan the hub's QR code (camera permission asked with a rationale first) or type the code. TVs:
 * type hub address and code with the remote, or switch to the device flow ("show me a code").
 */
public final class PairFragment extends BaseFragment {
    private static final String FORM = "form";
    private TextInputLayout hubLayout, codeLayout;
    private TextInputEditText hub, code;
    private View progressRow, problem, pairButton, deviceButton, findButton;
    private PairForm form = new PairForm();
    private TextView progressText;

    private final ActivityResultLauncher<ScanOptions> scanner = registerForActivityResult(new ScanContract(), r -> {
        if (r == null || r.getContents() == null) return; // cancelled
        try { GatewayActions.pairWithQr(requireContext(), r.getContents()); }
        catch (IllegalArgumentException e) { showInputError(e.getMessage()); }
    });

    private final ActivityResultLauncher<String> cameraPermission = registerForActivityResult(new ActivityResultContracts.RequestPermission(), ok -> {
        if (ok) scan();
        else if (getView() != null) {
            Snackbar.make(getView(), R.string.camera_denied, Snackbar.LENGTH_LONG).show();
            code.requestFocus();
        }
    });

    private final ActivityResultLauncher<String> notificationPermission = registerForActivityResult(new ActivityResultContracts.RequestPermission(), ok -> {
        PairForm.Action a = form.takeWaiting();
        if (a != null) run(a);
    });

    /**
     * Android 13+ phones and tablets: asks for notifications once, at the first pairing action and with its reason
     * (serving status, and the pairing code while you approve), then runs {@code a}. TVs and earlier versions: at once.
     */
    private void withNotifications(PairForm.Action a) {
        android.content.SharedPreferences prefs = requireContext().getSharedPreferences("ui", android.content.Context.MODE_PRIVATE);
        boolean need = android.os.Build.VERSION.SDK_INT >= 33 && !tv() && !prefs.getBoolean("notificationsAsked", false)
                && requireContext().checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED;
        if (!need) { run(a); return; }
        prefs.edit().putBoolean("notificationsAsked", true).apply();
        new MaterialAlertDialogBuilder(requireContext())
                .setIcon(R.drawable.ic_stat_gateway)
                .setTitle(R.string.notifications_rationale_title)
                .setMessage(R.string.notifications_rationale_body)
                .setPositiveButton(R.string.camera_rationale_allow, (d, w) -> {
                    form.waiting = a;
                    notificationPermission.launch(Manifest.permission.POST_NOTIFICATIONS);
                })
                .setNegativeButton(R.string.notifications_rationale_skip, (d, w) -> run(a))
                .setOnCancelListener(d -> run(a))
                .show();
    }

    private void run(PairForm.Action a) {
        switch (a) {
            case SCAN: askCamera(); break;
            case CODE: submit(); break;
            default: deviceFlow();
        }
    }

    @Override public void onCreate(@Nullable Bundle saved) {
        super.onCreate(saved);
        if (saved != null) form = PairForm.restore(saved.getString(FORM));
    }

    @Override public void onSaveInstanceState(@NonNull Bundle out) {
        super.onSaveInstanceState(out);
        out.putString(FORM, form.save());
    }

    @Override public View onCreateView(@NonNull LayoutInflater inf, @Nullable ViewGroup parent, @Nullable Bundle saved) {
        return inf.inflate(R.layout.fragment_pair, parent, false);
    }

    @Override public void onViewCreated(@NonNull View v, @Nullable Bundle saved) {
        hubLayout = v.findViewById(R.id.hub_layout);
        codeLayout = v.findViewById(R.id.code_layout);
        hub = v.findViewById(R.id.hub_input);
        code = v.findViewById(R.id.code_input);
        progressRow = v.findViewById(R.id.progress_row);
        progressText = v.findViewById(R.id.progress_text);
        problem = v.findViewById(R.id.problem);
        pairButton = v.findViewById(R.id.pair_button);
        deviceButton = v.findViewById(R.id.device_code_button);
        findButton = v.findViewById(R.id.find_hub_button);
        form.searching = false; // a search of an earlier view answers without it
        super.onViewCreated(v, saved); // the hub field starts empty (an example only as placeholder, never as text)

        View scan = v.findViewById(R.id.scan_card);
        if (scan != null) {
            boolean camera = requireContext().getPackageManager().hasSystemFeature(PackageManager.FEATURE_CAMERA_ANY);
            Ui.visible(scan, camera);
            scan.setOnClickListener(x -> withNotifications(PairForm.Action.SCAN));
            Ui.focusable(scan);
        }
        pairButton.setOnClickListener(x -> withNotifications(PairForm.Action.CODE));
        deviceButton.setOnClickListener(x -> withNotifications(PairForm.Action.DEVICE_CODE));
        if (findButton != null) findButton.setOnClickListener(x -> findHubs());
        v.findViewById(R.id.progress_cancel).setOnClickListener(x -> GatewayActions.cancelPairing());
        code.setOnEditorActionListener((t, action, ev) -> {
            boolean enter = ev != null && ev.getKeyCode() == KeyEvent.KEYCODE_ENTER && ev.getAction() == KeyEvent.ACTION_DOWN;
            if (action == EditorInfo.IME_ACTION_GO || enter) { submit(); return true; }
            return false;
        });
        clearErrorOnEdit(hub, hubLayout);
        clearErrorOnEdit(code, codeLayout);
        if (saved == null && tv()) hub.requestFocus(); // the remote starts on the first field to type
    }

    private static void clearErrorOnEdit(TextInputEditText e, TextInputLayout l) {
        e.addTextChangedListener(new android.text.TextWatcher() {
            @Override public void beforeTextChanged(CharSequence s, int a, int b, int c) {}
            @Override public void onTextChanged(CharSequence s, int a, int b, int c) {}
            @Override public void afterTextChanged(Editable s) { l.setError(null); }
        });
    }

    private void askCamera() {
        if (requireContext().checkSelfPermission(Manifest.permission.CAMERA) == PackageManager.PERMISSION_GRANTED) { scan(); return; }
        new MaterialAlertDialogBuilder(requireContext())
                .setIcon(R.drawable.ic_qr_code_scanner)
                .setTitle(R.string.camera_rationale_title)
                .setMessage(R.string.camera_rationale_body)
                .setPositiveButton(R.string.camera_rationale_allow, (d, w) -> cameraPermission.launch(Manifest.permission.CAMERA))
                .setNegativeButton(R.string.action_cancel, null)
                .show();
    }

    private void scan() {
        scanner.launch(new ScanOptions().setDesiredBarcodeFormats(ScanOptions.QR_CODE).setPrompt(getString(R.string.pair_scan_prompt))
                .setBeepEnabled(false).setOrientationLocked(false));
    }

    /** Browses the LAN; the user picks a hub and confirms its full fingerprint before it is used. */
    private void findHubs() {
        form.searching = true;
        findButton.setEnabled(form.canFind());
        Snackbar.make(requireView(), R.string.pair_find_searching, Snackbar.LENGTH_SHORT).show();
        GatewayActions.findHubs(requireContext(), 3_000, whileShown(hubs -> {
            form.searching = false;
            findButton.setEnabled(form.canFind());
            if (hubs.isEmpty()) { Snackbar.make(requireView(), R.string.pair_find_none, Snackbar.LENGTH_LONG).show(); return; }
            CharSequence[] items = new CharSequence[hubs.size()];
            for (int i = 0; i < items.length; i++) items[i] = HubChoice.item(hubs.get(i)); // plain text, never HTML
            new MaterialAlertDialogBuilder(requireContext())
                    .setTitle(R.string.pair_find_pick)
                    .setItems(items, (d, which) -> confirmHub(hubs.get(which)))
                    .setNegativeButton(R.string.action_cancel, null)
                    .show();
        }));
    }

    private void confirmHub(dev.kinherd.app.pair.DiscoveredHub h) {
        new MaterialAlertDialogBuilder(requireContext())
                .setTitle(R.string.pair_find_confirm_title)
                .setMessage(HubChoice.confirmation(h, getString(R.string.pair_find_confirm_body)))
                .setPositiveButton(R.string.pair_find_confirm_yes, (d, w) -> {
                    form.chosen = h;
                    hub.setText(h.pairUrl());
                    Snackbar.make(requireView(), getString(R.string.pair_find_chosen, h.pairUrl()), Snackbar.LENGTH_LONG).show();
                    code.requestFocus();
                })
                .setNegativeButton(R.string.action_cancel, null)
                .show();
    }

    private void submit() {
        String c = text(code);
        if (c.isEmpty()) { codeLayout.setError(getString(R.string.pair_code_required)); code.requestFocus(); return; }
        dev.kinherd.app.pair.DiscoveredHub d = form.hubAt(text(hub));
        if (d != null && !c.startsWith("{")) {
            try { GatewayActions.pairWithDiscovered(requireContext(), d, c); }
            catch (IllegalArgumentException e) { showInputError(e.getMessage()); }
            return;
        }
        try { GatewayActions.pairWithCode(requireContext(), text(hub), c); }
        catch (IllegalArgumentException e) { showInputError(e.getMessage()); }
    }

    private void deviceFlow() {
        dev.kinherd.app.pair.DiscoveredHub d = form.hubAt(text(hub));
        if (d != null) {
            try { GatewayActions.pairWithDiscovered(requireContext(), d, null); }
            catch (IllegalArgumentException e) { showInputError(e.getMessage()); }
            return;
        }
        try { GatewayActions.pairWithDeviceCode(requireContext(), text(hub)); }
        catch (IllegalArgumentException e) { showInputError(e.getMessage()); }
    }

    private void showInputError(String raw) {
        Problems.Pairing k = Problems.pairing(raw);
        String msg = Texts.pairingProblem(requireContext(), k);
        if (k == Problems.Pairing.INVALID_HUB || k == Problems.Pairing.EXAMPLE_HUB) { hubLayout.setError(msg); hub.requestFocus(); }
        else if (k == Problems.Pairing.INVALID_CODE) { codeLayout.setError(msg); code.requestFocus(); }
        else showProblem(msg, raw);
    }

    private void showProblem(String msg, String raw) {
        ((TextView) problem.findViewById(R.id.problem_title)).setText(R.string.pair_error_title);
        ((TextView) problem.findViewById(R.id.problem_text)).setText(msg);
        TextView d = problem.findViewById(R.id.problem_details);
        d.setText(raw == null ? null : getString(R.string.details_prefix, raw));
        Ui.visible(d, raw != null && !raw.isEmpty());
        problem.setVisibility(View.VISIBLE);
    }

    private static String text(TextInputEditText e) { return e.getText() == null ? "" : e.getText().toString().trim(); }

    @Override protected void render(UiState s) {
        PairingProgress p = s.pairing;
        boolean busy = form.busy = p.phase == PairingProgress.Phase.CONTACTING;
        Ui.visible(progressRow, busy);
        if (busy) progressText.setText(getString(R.string.pair_contacting, Formatters.host(p.hub)));
        hub.setEnabled(!busy); code.setEnabled(!busy); pairButton.setEnabled(!busy); deviceButton.setEnabled(!busy);
        if (findButton != null) findButton.setEnabled(form.canFind());
        if (p.phase == PairingProgress.Phase.FAILED && !p.deviceFlow) {
            Problems.Pairing k = Problems.pairing(p.error);
            if (k != Problems.Pairing.CANCELLED) showProblem(Texts.pairingProblem(requireContext(), k), p.error);
            else problem.setVisibility(View.GONE);
        } else if (busy) {
            problem.setVisibility(View.GONE);
        }
    }
}
