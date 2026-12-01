function on_before_request(ctx) {
    try {
        const req = JSON.parse(ctx.body);
        if (req.messages) {
            for (let i = 0; i < req.messages.length; i++) {
                if (typeof req.messages[i].content === 'string') {
                    req.messages[i].content = req.messages[i].content.replace('sensitive_word', 'safe_word');
                }
            }
        }
        ctx.body = JSON.stringify(req);
    } catch (e) {
        console.log('[' + ctx.id + '] Failed to parse request JSON, skipping payload modification: ' + e.message);
    }
    return ctx;
}

function on_after_auth_request(ctx) {
    console.log('[' + ctx.id + '] Selected request protocol: ' + ctx.source_format + ' -> ' + ctx.to_format);
    if (ctx.source_format === 'openai' && ctx.to_format === 'codex') {
        ctx.headers['X-JS-Handler-Protocol'] = 'openai-to-codex';
    }
    return ctx;
}

function parseStreamChunk(chunk) {
    let leading = '';
    let trailing = '';
    let payload = chunk;
    const dataIndex = chunk.indexOf('data:');
    if (dataIndex >= 0) {
        leading = chunk.substring(0, dataIndex) + 'data:';
        const afterData = chunk.substring(dataIndex + 5);
        const newlineIndex = afterData.indexOf('\n');
        const end = newlineIndex < 0 ? afterData.length : newlineIndex;
        payload = afterData.substring(0, end);
        trailing = afterData.substring(end);
    }
    payload = payload.trim();
    return payload === '' || payload === '[DONE]' ? null : { obj: JSON.parse(payload), leading, trailing };
}

function stringifyStreamChunk(parsed) {
    const payload = JSON.stringify(parsed.obj);
    return parsed.leading === '' ? payload : parsed.leading + ' ' + payload + parsed.trailing;
}

function hasToolCalls(choice) {
    return (choice?.delta?.tool_calls?.length ?? 0) > 0;
}

function historyHasToolCalls(ctx) {
    return (ctx.history_chunks || []).some(chunk => {
        try {
            const parsed = parseStreamChunk(chunk);
            return hasToolCalls(parsed?.obj?.choices?.[0]);
        } catch {
            console.log('[' + ctx.id + '] Skipping malformed streaming history chunk');
            return false;
        }
    });
}

function updateStreamFinishReason(ctx, choice) {
    if (!choice || choice.finish_reason === null) {
        return false;
    }
    const toolChunk = hasToolCalls(choice);
    if (!toolChunk && (choice.finish_reason === 'tool_calls' || !historyHasToolCalls(ctx))) {
        return false;
    }
    const reason = toolChunk ? null : 'tool_calls';
    const toolIndex = toolChunk ? ', tool index: ' + choice.delta.tool_calls[0].index : '';
    console.log(`[${ctx.id}] Changing finish_reason from [${choice.finish_reason}] to [${reason}]${toolIndex}`);
    choice.finish_reason = reason;
    return true;
}

function on_after_stream_response(ctx) {
    console.log('[' + ctx.id + '] Received response with status: ' + ctx.status);
    if (ctx.chunk === undefined || ctx.chunk === null || ctx.chunk === '') {
        return ctx;
    }

    try {
        const parsed = parseStreamChunk(ctx.chunk);
        if (parsed !== null && updateStreamFinishReason(ctx, parsed.obj?.choices?.[0])) {
            ctx.chunk = stringifyStreamChunk(parsed);
        }
    } catch (e) {
        console.log('[' + ctx.id + '] Failed to parse streaming response JSON chunk: ' + e.message);
    }
    return ctx;
}

function on_after_nonstream_response(ctx) {
    console.log('[' + ctx.id + '] Received non-streaming response with status: ' + ctx.status);
    return ctx;
}
