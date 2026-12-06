import { useState, useEffect } from 'react';
import { api } from '@/lib/api-client';

export type OAuthClient = {
    clientId: string;
    userId: number;
    name: string;
    description: string;
    clientSecret?: string;
    /** the server and permissions the client is limited to; none means the whole account */
    serverId?: string;
    serverName?: string;
    scopes?: string[];
};

/** The API sends client_id and client_secret; the page works with camelCase. */
function toOAuthClient(raw: any): OAuthClient {
    return {
        clientId: raw?.client_id ?? raw?.clientId ?? '',
        userId: raw?.userId ?? 0,
        name: raw?.name ?? '',
        description: raw?.description ?? '',
        clientSecret: raw?.client_secret ?? raw?.clientSecret ?? undefined,
        serverId: raw?.serverId || undefined,
        serverName: raw?.serverName || undefined,
        scopes: Array.isArray(raw?.scopes) ? raw.scopes : undefined,
    };
}

export function useProfile() {
    const [otpEnabled, setOtpEnabled] = useState(false);
    const [oauthClients, setOauthClients] = useState<OAuthClient[]>([]);
    const [sessionExpiration, setSessionExpiration] = useState<string>('1h');
    const [loading, setLoading] = useState(false);
    const [error, setError] = useState<Error | null>(null);

    const fetchSessionExpiration = async () => {
        try {
            const data = await api.get('/api/userSettings');
            if (Array.isArray(data)) {
                const entry = data.find((s: any) => s?.key === 'session_expiration');
                setSessionExpiration(entry?.value ? String(entry.value) : '1h');
            }
        } catch (e: any) {
            console.error('Failed to fetch user settings:', e);
        }
    };

    const updateSessionExpiration = async (value: string) => {
        setLoading(true);
        try {
            await api.put('/api/userSettings/session_expiration', { value });
            setSessionExpiration(value || '1h');
            setError(null);
        } catch (e: any) {
            setError(e);
            throw e;
        } finally {
            setLoading(false);
        }
    };

    const fetchOtpStatus = async () => {
        try {
            const data = await api.get('/api/self/otp');
            setOtpEnabled(data.otpEnabled);
        } catch (e: any) {
            console.error('Failed to fetch OTP status:', e);
        }
    };

    const fetchOauthClients = async () => {
        try {
            const data = await api.get('/api/self/oauth2');
            setOauthClients(Array.isArray(data) ? data.map(toOAuthClient) : []);
        } catch (e: any) {
            console.error('Failed to fetch OAuth clients:', e);
        }
    };

    const updateDetails = async (details: { username?: string; email?: string; password?: string; newPassword?: string }) => {
        setLoading(true);
        try {
            await api.put('/api/self', details);
            setError(null);
        } catch (e: any) {
            setError(e);
            throw e;
        } finally {
            setLoading(false);
        }
    };

    const startOtpEnroll = async () => {
        try {
            return await api.post('/api/self/otp', {});
        } catch (e: any) {
            console.error('Failed to start OTP enroll:', e);
            throw e;
        }
    };

    const validateOtpEnroll = async (token: string) => {
        try {
            const res = await api.put('/api/self/otp', { token });
            await fetchOtpStatus();
            return res;
        } catch (e: any) {
            console.error('Failed to validate OTP enroll:', e);
            throw e;
        }
    };

    const disableOtp = async (token: string) => {
        try {
            await api.delete(`/api/self/otp/${token}`);
            await fetchOtpStatus();
        } catch (e: any) {
            console.error('Failed to disable OTP:', e);
            throw e;
        }
    };

    const regenerateRecoveryCodes = async (token: string) => {
        try {
            return await api.post('/api/self/otp/recovery', { token });
        } catch (e: any) {
            console.error('Failed to regenerate recovery codes:', e);
            throw e;
        }
    };

    const createOauthClient = async (client: { name: string; description: string; serverId?: string; scopes?: string[] }) => {
        try {
            const res = await api.post('/api/self/oauth2', client);
            await fetchOauthClients();
            // the secret is only in this answer: the page shows it once
            return toOAuthClient(res);
        } catch (e: any) {
            console.error('Failed to create OAuth client:', e);
            throw e;
        }
    };

    const deleteOauthClient = async (clientId: string) => {
        try {
            await api.delete(`/api/self/oauth2/${encodeURIComponent(clientId)}`);
            await fetchOauthClients();
        } catch (e: any) {
            console.error('Failed to delete OAuth client:', e);
            throw e;
        }
    };

    useEffect(() => {
        void fetchOtpStatus();
        void fetchOauthClients();
        void fetchSessionExpiration();
    }, []);

    return {
        otpEnabled,
        oauthClients,
        sessionExpiration,
        loading,
        error,
        updateDetails,
        updateSessionExpiration,
        startOtpEnroll,
        validateOtpEnroll,
        disableOtp,
        regenerateRecoveryCodes,
        createOauthClient,
        deleteOauthClient,
        refresh: () => { void fetchOtpStatus(); void fetchOauthClients(); void fetchSessionExpiration(); }
    };
}
