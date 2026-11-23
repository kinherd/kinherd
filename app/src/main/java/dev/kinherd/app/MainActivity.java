// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import android.content.Context;
import android.content.Intent;
import android.content.res.Configuration;
import android.os.Bundle;
import android.os.Handler;
import android.os.Looper;
import android.util.Log;
import android.view.WindowManager;

import androidx.activity.EdgeToEdge;
import androidx.appcompat.app.AppCompatActivity;
import androidx.fragment.app.Fragment;
import androidx.fragment.app.FragmentManager;

import com.google.android.material.color.DynamicColors;

import dev.kinherd.app.ui.DeviceCodeFragment;
import dev.kinherd.app.ui.GatewayInput;
import dev.kinherd.app.ui.GatewayMonitor;
import dev.kinherd.app.ui.HomeFragment;
import dev.kinherd.app.ui.LicencesFragment;
import dev.kinherd.app.ui.MarketRepository;
import dev.kinherd.app.ui.ModelDetailFragment;
import dev.kinherd.app.ui.Navigator;
import dev.kinherd.app.ui.PairFragment;
import dev.kinherd.app.ui.PairingProgress;
import dev.kinherd.app.ui.PreviewScript;
import dev.kinherd.app.ui.Prompt;
import dev.kinherd.app.ui.PromptDialog;
import dev.kinherd.app.ui.SettingsFragment;
import dev.kinherd.app.ui.Ui;
import dev.kinherd.app.ui.UiState;
import dev.kinherd.app.ui.WaitingFragment;
import dev.kinherd.app.ui.WelcomeFragment;

/**
 * The app's single activity. The top-level screen follows the gateway's state ({@link UiState.Screen}: welcome,
 * device code, waiting for approval, dashboard); Pair, Model detail, Settings and Licences are pushed on top.
 *
 * <p>Entry points kept from the original control screen: {@code --ez start true} enables and starts the gateway;
 * the {@code pair} extra (from {@code kinherd device add --intent}) only ever queues an on-screen confirmation;
 * provisioning files pushed over adb are checked on every resume (see {@link GatewayActions}).
 */
public class MainActivity extends AppCompatActivity implements Navigator {
    private static final String ROOT = "root", TAG_ROOT = "root";
    private UiState.Screen root;
    private UiState latest;
    private PreviewScript preview;
    private final Handler h = new Handler(Looper.getMainLooper());

    /** Debug preview only (-PuiPreviewFontScale): render the tour at another font scale for review screenshots. */
    @Override protected void attachBaseContext(Context base) {
        float fs = BuildConfig.UI_PREVIEW ? BuildConfig.UI_PREVIEW_FONT_SCALE : 0f;
        if (fs > 0f) {
            Configuration c = new Configuration(base.getResources().getConfiguration());
            c.fontScale = fs;
            base = base.createConfigurationContext(c);
        }
        super.attachBaseContext(base);
    }

    @Override protected void onCreate(Bundle b) {
        boolean tv = Ui.isTv(this);
        if (!tv) DynamicColors.applyToActivityIfAvailable(this); // Android 12+ wallpaper colors on phones; TVs keep the brand palette
        EdgeToEdge.enable(this);
        super.onCreate(b);
        setContentView(R.layout.activity_main);
        if (b != null && b.getString(ROOT) != null) root = UiState.Screen.valueOf(b.getString(ROOT));
        // the notification permission is asked on the Pair screen, with its reason (PairFragment), not cold here

        preview = BuildConfig.UI_PREVIEW ? loadPreview() : null;
        GatewayMonitor.get().install(preview != null ? new PreviewSource(preview) : new GatewayStatusSource(this));
        if (preview != null && preview.market() != null) MarketRepository.get().installFixed(preview.market());
        else MarketRepository.get().install(new HubMarketClient());
        if (b == null && getIntent().getBooleanExtra("start", false)) GatewayActions.startFromIntent(this);
        if (preview == null) handlePairIntent(getIntent());
        GatewayMonitor.get().observe(this, this::onState);
        GatewayActions.prompt().observe(this, this::onPrompt);
        GatewayActions.notices().observe(this, this::onNotice);
        if (preview != null) { // screenshots: keep the screen on and wake a TV out of its ambient screensaver
            getWindow().addFlags(WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON);
            setTurnScreenOn(true);
            setShowWhenLocked(true);
            previewStep(0);
        }
    }

    @Override protected void onNewIntent(Intent i) {
        super.onNewIntent(i);
        setIntent(i);
        if (preview == null) handlePairIntent(i);
    }

    @Override protected void onResume() {
        super.onResume();
        if (preview == null) { // in-app update from the hub: at start, then at most daily (docs/UPDATES.md)
            AppUpdater.get(this).resumed(this);
            AppUpdater.get(this).maybeCheck();
        }
        if (preview == null) GatewayActions.checkProvisioningFiles(this);
        if (preview == null) GatewayActions.resumeServing(this); // a TV firmware that blocks auto-start (TCL) leaves it stopped after an update or reboot
        if (preview == null) GatewayActions.reofferPublisherKeys(this); // offers left unanswered before a restart / power-off
        if (latest != null) onState(latest); // a state that arrived while the fragment state was saved
        GatewayMonitor.get().refresh();
    }

    @Override protected void onSaveInstanceState(Bundle out) {
        super.onSaveInstanceState(out);
        if (root != null) out.putString(ROOT, root.name());
    }

    /**
     * {@code adb shell am start -n dev.kinherd.app/.MainActivity --es pair '{"v":1,"hub":…,"code":…}'}. Any app can
     * send this intent, so it never pairs by itself: the user confirms on screen, automatic recipes stay off.
     */
    private void handlePairIntent(Intent i) {
        String json = i == null ? null : i.getStringExtra("pair");
        if (json == null) return;
        i.removeExtra("pair"); // not again on rotation
        GatewayActions.pairingIntent(this, json);
    }

    // ---- routing ----

    private void onState(UiState s) {
        latest = s;
        FragmentManager fm = getSupportFragmentManager();
        if (fm.isStateSaved()) return; // applied again in onResume
        if (s.screen == root && fm.findFragmentById(R.id.container) != null) return; // same screen (or one pushed on it)
        root = s.screen;
        fm.popBackStackImmediate(null, FragmentManager.POP_BACK_STACK_INCLUSIVE);
        fm.beginTransaction().setReorderingAllowed(true).setTransition(androidx.fragment.app.FragmentTransaction.TRANSIT_FRAGMENT_FADE)
                .replace(R.id.container, rootFragment(s.screen), TAG_ROOT).commit();
    }

    private static Fragment rootFragment(UiState.Screen s) {
        switch (s) {
            case DEVICE_CODE: return new DeviceCodeFragment();
            case WAITING: return new WaitingFragment();
            case HOME: return new HomeFragment();
            default: return new WelcomeFragment();
        }
    }

    private void push(Fragment f, String name) {
        FragmentManager fm = getSupportFragmentManager();
        if (fm.isStateSaved()) return;
        fm.beginTransaction().setReorderingAllowed(true).setTransition(androidx.fragment.app.FragmentTransaction.TRANSIT_FRAGMENT_OPEN)
                .replace(R.id.container, f, name).addToBackStack(name).commit();
    }

    @Override public void openPair() {
        GatewayActions.dismissPairing(); // a stale failure from earlier is not shown on a fresh form
        push(new PairFragment(), "pair");
    }

    @Override public void openSettings() { push(new SettingsFragment(), "settings"); }

    @Override public void openModel(String modelId) { push(ModelDetailFragment.of(modelId), "model"); }

    @Override public void openLicences() { push(new LicencesFragment(), "licences"); }

    @Override public void back() { getOnBackPressedDispatcher().onBackPressed(); }

    // ---- prompts ----

    /** The last notice shown, process-wide: LiveData replays the latest one into a recreated activity. */
    private static long noticeShown;

    /** A one-line result (e.g. of the Trust tap) as a Snackbar on whatever screen is open; each once. */
    private void onNotice(GatewayActions.Notice n) {
        if (n == null || n.id <= noticeShown) return;
        noticeShown = n.id;
        android.view.View root = findViewById(R.id.container);
        if (root != null) com.google.android.material.snackbar.Snackbar.make(root, n.text, com.google.android.material.snackbar.Snackbar.LENGTH_LONG).show();
    }

    private void onPrompt(Prompt p) {
        FragmentManager fm = getSupportFragmentManager();
        if (fm.isStateSaved()) return;
        Fragment shown = fm.findFragmentByTag(PromptDialog.TAG);
        if (p == null) { // answered or withdrawn: nothing may stay on screen
            if (shown instanceof PromptDialog) ((PromptDialog) shown).dismissAllowingStateLoss();
            return;
        }
        if (shown instanceof PromptDialog && ((PromptDialog) shown).promptId() == p.id) return;
        if (shown instanceof PromptDialog) ((PromptDialog) shown).dismissAllowingStateLoss();
        PromptDialog.of(p.id).show(fm, PromptDialog.TAG);
    }

    // ---- debug UI preview (-PuiPreview=true) ----

    private static PreviewScript loadPreview() {
        try { return (PreviewScript) Class.forName("dev.kinherd.app.debug.UiPreview").getDeclaredConstructor().newInstance(); }
        catch (Throwable t) { Log.w("aigw-ui", "no UI preview in this build", t); return null; }
    }

    /** Fake facts for the preview; publishes the step's pairing progress alongside. */
    private static final class PreviewSource implements dev.kinherd.app.ui.StatusSource {
        private final PreviewScript script;
        volatile int step;
        PreviewSource(PreviewScript s) { script = s; }
        @Override public GatewayInput collect() {
            PairingProgress.publish(script.pairing(step));
            return script.input(step);
        }
    }

    private void previewStep(int step) {
        if (isFinishing() || isDestroyed()) return;
        int n = step % preview.steps();
        Log.i("aigw-ui", "preview step " + n + ": " + preview.label(n));
        GatewayActions.previewMode(true);
        GatewayActions.clearPrompts();
        PreviewSource src = new PreviewSource(preview);
        src.step = n;
        GatewayMonitor.get().install(src);
        FragmentManager fm = getSupportFragmentManager();
        if (!fm.isStateSaved()) fm.popBackStackImmediate(null, FragmentManager.POP_BACK_STACK_INCLUSIVE);
        String overlay = preview.overlay(n);
        h.postDelayed(() -> {
            if (overlay == null || isFinishing()) return;
            if (overlay.equals("pair")) openPair();
            else if (overlay.equals("settings")) openSettings();
            else if (overlay.equals("licences")) openLicences();
            else if (overlay.startsWith("model:")) openModel(overlay.substring(6));
            else if (overlay.equals("confirm")) GatewayActions.previewConfirm("{\"v\":1,\"hub\":\"https://hub.example.com\",\"code\":\"K7TQ3MZA\","
                    + "\"publishers\":[\"9f5f41fe560113f7\"],\"hubCertSha256\":\"3f2a91c07be4d1025a6e0b3c9d8f7a61e2b4c5d6f708192a3b4c5d6e7f809a1b\"}");
            else if (overlay.equals("trust")) GatewayActions.previewTrust("9f5f41fe560113f7", "MCowBQYDK2VwAyEAGb9ECWmEzf6FQbrBZ9w7lshQhqowtrbLDFw4rXAxZuE=");
            else if (overlay.equals("reset")) {
                Fragment f = fm.findFragmentByTag(TAG_ROOT);
                if (f != null) dev.kinherd.app.ui.ConfirmDialog.resetPairing(f);
            }
        }, 600);
        h.postDelayed(() -> previewStep(n + 1), preview.stepMs());
    }

    @Override protected void onDestroy() {
        h.removeCallbacksAndMessages(null);
        super.onDestroy();
    }
}
