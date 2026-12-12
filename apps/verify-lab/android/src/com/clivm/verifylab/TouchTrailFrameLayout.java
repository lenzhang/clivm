package com.clivm.verifylab;

import android.content.Context;
import android.graphics.Canvas;
import android.graphics.Paint;
import android.os.SystemClock;
import android.util.AttributeSet;
import android.view.MotionEvent;
import android.widget.FrameLayout;

import java.util.ArrayDeque;

public final class TouchTrailFrameLayout extends FrameLayout {
    private static final long FADE_MS = 500;
    private static final int CORAL = 0xFFFF4C69;
    private static final int CYAN = 0xFF08E6FF;
    private final ArrayDeque<Sample> trail = new ArrayDeque<>();
    private final Paint ink = new Paint(Paint.ANTI_ALIAS_FLAG);

    private static final class Sample {
        final float x, y;
        final long time;

        Sample(float x, float y, long time) {
            this.x = x;
            this.y = y;
            this.time = time;
        }
    }

    public TouchTrailFrameLayout(Context context, AttributeSet attrs) {
        super(context, attrs);
        ink.setStrokeCap(Paint.Cap.ROUND);
        ink.setStyle(Paint.Style.STROKE);
    }

    @Override public boolean dispatchTouchEvent(MotionEvent ev) {
        if (ev.getActionMasked() == MotionEvent.ACTION_DOWN) {
            trail.clear();
        }
        for (int i = 0; i < ev.getHistorySize(); i++) {
            trail.add(new Sample(ev.getHistoricalX(i), ev.getHistoricalY(i), ev.getHistoricalEventTime(i)));
        }
        trail.add(new Sample(ev.getX(), ev.getY(), ev.getEventTime()));
        postInvalidateOnAnimation();
        return super.dispatchTouchEvent(ev);
    }

    @Override protected void dispatchDraw(Canvas canvas) {
        super.dispatchDraw(canvas);
        long now = SystemClock.uptimeMillis();
        while (!trail.isEmpty() && now - trail.peek().time >= FADE_MS) {
            trail.remove();
        }
        if (trail.isEmpty()) return;

        Sample previous = null;
        float opacity = 0;
        for (Sample point : trail) {
            opacity = 1f - (now - point.time) / (float) FADE_MS;
            if (previous != null) {
                stroke(CYAN, 24, 60 * opacity);
                canvas.drawLine(previous.x, previous.y, point.x, point.y, ink);
                stroke(CYAN, 9, 255 * opacity);
                canvas.drawLine(previous.x, previous.y, point.x, point.y, ink);
            }
            previous = point;
        }
        Sample tip = trail.getLast();
        stroke(CORAL, 22, 75 * opacity);
        canvas.drawCircle(tip.x, tip.y, 28, ink);
        stroke(CORAL, 8, 255 * opacity);
        canvas.drawCircle(tip.x, tip.y, 28, ink);
        stroke(0xFFFFFFFF, 3, 240 * opacity);
        canvas.drawCircle(tip.x, tip.y, 22, ink);
        postInvalidateOnAnimation();
    }

    private void stroke(int color, float width, float alpha) {
        ink.setColor(color);
        ink.setStrokeWidth(width);
        ink.setAlpha(Math.round(alpha));
    }
}
